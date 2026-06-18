package tsparse

import (
	"sync"
	"time"
)

const nullPID = 0x1FFF

// Parser holds per-stream parse state. The owning reader drives Feed and Tick
// inline on one goroutine, so in normal operation they never overlap. The
// table-tracking state (lastPAT/patSeen/pmtPIDs/lastPMT) is nonetheless guarded
// by tablesMu because it is the only state both methods touch: this makes the
// Parser safe by construction and lets `go test -race` catch any future change
// that drives Tick from a separate goroutine. The per-packet hot path
// (continuity, RTP, atomic counters) stays lock-free. Stats itself is atomic so
// the collector reads concurrently.
type Parser struct {
	stats        *Stats
	tableTimeout time.Duration

	lastCC  map[uint16]uint8 // pid -> last continuity_counter seen with payload
	ccInit  map[uint16]bool
	dupSeen map[uint16]bool // pid -> a duplicate CC has already been observed (TR 101 290: one is legal)

	rtpInit bool
	lastSeq uint16

	jitterInit bool
	prevArr    time.Time
	prevTS     uint32
	jitter     float64 // RFC 3550 interarrival jitter, seconds

	// tablesMu guards the four fields below; taken only on PUSI packets (cold)
	// and once per Tick, never on the per-packet hot path.
	tablesMu sync.Mutex
	lastPAT  time.Time
	patSeen  bool
	pmtPIDs  map[uint16]bool
	lastPMT  map[uint16]time.Time

	lastTickBytes uint64
	lastTickTime  time.Time
}

// ResetLink clears the link-layer parse baseline (per-PID continuity and RTP
// sequence/jitter state) without touching the time-based machinery (bitrate
// window, PAT/PMT freshness). A Reader calls it on every socket reconnect: the
// new socket starts a fresh CC/RTP baseline, but the byte-delta and table
// timeout windows must keep spanning the outage so Tick can keep producing
// fresh telemetry while the link is down.
func (p *Parser) ResetLink() {
	clear(p.lastCC)
	clear(p.ccInit)
	clear(p.dupSeen)
	p.rtpInit = false
	p.jitterInit = false
	p.jitter = 0
}

// NewParser returns a parser writing into st.
func NewParser(st *Stats, tableTimeout time.Duration) *Parser {
	return &Parser{
		stats:        st,
		tableTimeout: tableTimeout,
		lastCC:       make(map[uint16]uint8),
		ccInit:       make(map[uint16]bool),
		dupSeen:      make(map[uint16]bool),
		pmtPIDs:      make(map[uint16]bool),
		lastPMT:      make(map[uint16]time.Time),
	}
}

// Feed processes one datagram observed at time now.
func (p *Parser) Feed(now time.Time, dg []byte) {
	p.stats.Datagrams.Add(1)
	p.stats.Bytes.Add(uint64(len(dg)))
	p.stats.SetLastPacketUnixNano(now.UnixNano())

	tr, off, hdr, ok := Detect(dg)
	if !ok {
		p.stats.SyncLoss.Add(1)
		return
	}
	p.stats.SetTransport(tr)
	if tr == TransportRTP {
		p.feedRTP(now, hdr)
	}
	p.walkTS(now, dg[off:])
}

// walkTS iterates 188-byte TS packets, flagging sync loss on misalignment.
func (p *Parser) walkTS(now time.Time, b []byte) {
	for len(b) >= TSPacketSize {
		if b[0] != SyncByte {
			p.stats.SyncLoss.Add(1)
			return // give up on the rest of this datagram; it is unaligned
		}
		p.parsePacket(now, b[:TSPacketSize])
		b = b[TSPacketSize:]
	}
	if len(b) != 0 {
		p.stats.SyncLoss.Add(1)
	}
}

// parsePacket handles one TS packet header.
func (p *Parser) parsePacket(now time.Time, pkt []byte) {
	p.stats.TSPackets.Add(1)

	pid := uint16(pkt[1]&0x1f)<<8 | uint16(pkt[2])
	tsc := (pkt[3] >> 6) & 0x03
	afc := (pkt[3] >> 4) & 0x03
	cc := pkt[3] & 0x0f
	hasPayload := afc == 0x01 || afc == 0x03

	if tsc != 0 {
		p.stats.SetScrambled(true)
	}
	if pid == nullPID {
		return
	}
	// afc == 0x00 is a reserved/illegal adaptation_field_control value. Such a
	// packet is malformed; skip continuity/table checks so it does not corrupt
	// per-PID continuity state.
	if afc == 0x00 {
		return
	}
	p.checkContinuity(pid, cc, hasPayload, afc, pkt)
	p.checkTables(now, pid, pkt)
}

// checkContinuity implements TR 101 290 continuity_count_error.
// Per spec: CC increments by 1 (mod 16) only for packets carrying payload.
// One identical duplicate is legal; the discontinuity_indicator in the
// adaptation field suppresses the error.
func (p *Parser) checkContinuity(pid uint16, cc uint8, hasPayload bool, afc uint8, pkt []byte) {
	discontinuity := false
	if afc == 0x02 || afc == 0x03 { // adaptation field present
		if len(pkt) > 5 && pkt[4] > 0 {
			discontinuity = pkt[5]&0x80 != 0 // discontinuity_indicator
		}
	}

	last, seen := p.lastCC[pid]
	if !seen || discontinuity {
		p.dupSeen[pid] = false
		p.lastCC[pid] = cc
		return
	}

	var expected uint8
	if hasPayload {
		expected = (last + 1) & 0x0f
	} else {
		expected = last // no payload => CC unchanged
	}

	switch cc {
	case expected:
		// good advance; clears any pending duplicate state
		p.dupSeen[pid] = false
		p.lastCC[pid] = cc
	case last:
		// TR 101 290 §5.2.1: exactly one duplicate is legal. A second
		// consecutive identical CC is a continuity_count_error. Do not
		// advance lastCC so a further duplicate is still measured against last.
		if p.dupSeen[pid] {
			p.stats.ContinuityErrors.Add(1)
		} else {
			p.dupSeen[pid] = true
		}
	default:
		// real discontinuity
		p.stats.ContinuityErrors.Add(1)
		p.dupSeen[pid] = false
		p.lastCC[pid] = cc
	}
}

// checkTables records PAT/PMT presence. PAT (PID 0) advertises every program's
// PMT PID; PMT packets on those PIDs refresh their own last-seen time. Section
// parsing is intentionally minimal — presence/freshness is what TR 101 290 P1
// needs — but the PAT program loop follows the real PSI byte layout so it works
// against broadcast tables, not just synthetic fixtures.
//
// Every section is CRC_32-validated before its contents are trusted. The probe
// exists to watch impaired streams, so corrupt PAT/PMT packets are expected;
// without the check a single garbled PAT injects bogus PMT PIDs that then time
// out forever (false ts_pmt_errors) and leak into the tracking maps. A failed
// CRC increments ts_crc_errors_total (TR 101 290 CRC_error) and the section is
// dropped. The PMT-PID set is rebuilt from each valid PAT, so a lineup change
// (or a prior bad insert) prunes stale PIDs instead of accumulating them.
//
// Assumes a single-section PAT/PMT carried within one TS packet (the SPTS/IPTV
// norm); a multi-packet section cannot be CRC-validated here and is skipped
// rather than trusted. PMT detection depends on a well-formed PAT advertising
// the PMT PID; PMT sections on PIDs not listed in the PAT are not tracked.
// PAT/PMT timeout latency is bounded by tableTimeout, not the repetition rate.
func (p *Parser) checkTables(now time.Time, pid uint16, pkt []byte) {
	pusi := pkt[1]&0x40 != 0
	if !pusi {
		return
	}
	ptr := int(pkt[4])
	tidIdx := 5 + ptr
	if tidIdx+3 > len(pkt) {
		return
	}
	tableID := pkt[tidIdx]

	p.tablesMu.Lock()
	defer p.tablesMu.Unlock()

	// Only PAT (PID 0, table 0x00) and PMT (an advertised PID, table 0x02) are
	// sections we track. Any other PUSI packet — e.g. a PES start on a video PID,
	// where pkt[4] is not a pointer_field — must be left untouched and never
	// CRC-validated, or it would be miscounted as a CRC error.
	isPAT := pid == 0x0000 && tableID == 0x00
	isPMT := tableID == 0x02 && p.pmtPIDs[pid]
	if !isPAT && !isPMT {
		return
	}

	// Section layout from tidIdx (table_id): +1..+2 section_length (low 12 bits),
	// then section_length bytes ending with a 4-byte CRC_32.
	secLen := int(pkt[tidIdx+1]&0x0f)<<8 | int(pkt[tidIdx+2])
	secEnd := tidIdx + 3 + secLen
	if secLen < 4 || secEnd > len(pkt) {
		return // truncated or multi-packet section: cannot validate, do not trust
	}
	if mpegCRC32(pkt[tidIdx:secEnd]) != 0 {
		p.stats.CRCErrors.Add(1)
		return
	}

	if isPAT {
		p.lastPAT = now
		p.patSeen = true
		// Program entries are 4 bytes each from +8, ending before the 4-byte
		// CRC_32: program_number (2B) + program_map_PID (13 bits in the low part
		// of the next 2B). Rebuild the tracked set from this authoritative PAT.
		next := make(map[uint16]bool)
		for i := tidIdx + 8; i+4 <= secEnd-4; i += 4 {
			programNumber := uint16(pkt[i])<<8 | uint16(pkt[i+1])
			if programNumber == 0 {
				continue // network_PID (NIT), not a PMT
			}
			pmtPID := uint16(pkt[i+2]&0x1f)<<8 | uint16(pkt[i+3])
			if pmtPID == 0 {
				continue
			}
			next[pmtPID] = true
			if _, ok := p.lastPMT[pmtPID]; !ok {
				p.lastPMT[pmtPID] = now // seed so a brand-new PMT isn't instantly stale
			}
		}
		for id := range p.lastPMT {
			if !next[id] {
				delete(p.lastPMT, id) // no longer advertised: stop timing it out
			}
		}
		p.pmtPIDs = next
		return
	}
	p.lastPMT[pid] = now // isPMT: refresh freshness
}

// Tick is called on a fixed cadence (≈1s). It flags PAT/PMT timeouts and
// computes the bitrate gauge from the byte delta since the previous tick.
func (p *Parser) Tick(now time.Time) {
	p.tablesMu.Lock()
	if p.patSeen && now.Sub(p.lastPAT) > p.tableTimeout {
		p.stats.PATErrors.Add(1)
		p.lastPAT = now // re-arm so we count one error per timeout window
	}
	for pid, seen := range p.lastPMT {
		if now.Sub(seen) > p.tableTimeout {
			p.stats.PMTErrors.Add(1)
			p.lastPMT[pid] = now
		}
	}
	p.tablesMu.Unlock()

	if !p.lastTickTime.IsZero() {
		elapsed := now.Sub(p.lastTickTime).Seconds()
		if elapsed > 0 {
			bytes := p.stats.Bytes.Load()
			delta := bytes - p.lastTickBytes
			p.stats.SetBitrateBPS(uint64(float64(delta) * 8 / elapsed))
			p.lastTickBytes = bytes
		}
	} else {
		p.lastTickBytes = p.stats.Bytes.Load()
	}
	p.lastTickTime = now
}

const rtpClockHz = 90000 // MPEG-2 TS over RTP uses a 90 kHz clock

// RFC 3550 Appendix A.1 sequence-validity constants. A jump larger than these
// is treated as a genuine sequence reset (e.g. encoder restart) and re-baselined
// rather than counted as loss or reorder.
const (
	rtpMaxDropout  = 3000 // forward jump larger than this is a reset, not loss
	rtpMaxMisorder = 100  // backward jump larger than this is a reset, not reorder
)

// feedRTP accounts for loss, reorder, and RFC 3550 interarrival jitter using
// the 16-bit sequence number and 90 kHz timestamp.
func (p *Parser) feedRTP(now time.Time, hdr RTPHeader) {
	if !p.rtpInit {
		p.rtpInit = true
		p.lastSeq = hdr.Sequence
	} else {
		diff := int16(hdr.Sequence - p.lastSeq) // wrap-safe signed delta
		switch {
		case diff == 1:
			// in order
			p.lastSeq = hdr.Sequence
		case diff > 1 && diff <= rtpMaxDropout:
			// gap within the dropout window: real loss
			p.stats.RTPLost.Add(uint64(diff - 1))
			p.lastSeq = hdr.Sequence
		case diff <= 0 && diff >= -rtpMaxMisorder:
			// late or duplicate packet: reorder, do not advance baseline
			p.stats.RTPReorder.Add(1)
		default:
			// diff > rtpMaxDropout or diff < -rtpMaxMisorder: sequence reset
			// (encoder restart). Re-baseline without counting loss/reorder and
			// reset jitter state so the timestamp discontinuity does not spike
			// the EWMA. Must run before the jitter block below; setting
			// jitterInit=false makes that block skip its calc and re-seed.
			p.lastSeq = hdr.Sequence
			p.jitterInit = false
			p.jitter = 0
		}
	}

	// RFC 3550 §6.4.1 interarrival jitter, kept in seconds.
	if p.jitterInit {
		arrivalSec := now.Sub(p.prevArr).Seconds()
		tsDeltaSec := float64(int32(hdr.Timestamp-p.prevTS)) / rtpClockHz
		d := arrivalSec - tsDeltaSec
		if d < 0 {
			d = -d
		}
		p.jitter += (d - p.jitter) / 16
		p.stats.SetRTPJitterNanos(uint64(p.jitter * float64(time.Second)))
	}
	p.jitterInit = true
	p.prevArr = now
	p.prevTS = hdr.Timestamp
}
