package tsparse

import "time"

const nullPID = 0x1FFF

// Parser holds per-stream parse state. The owning reader drives Feed inline on
// one goroutine — it is the sole writer of every field here — so the Parser
// needs no internal locking. The collector reads concurrently, but only through
// the atomic Stats fields Feed publishes into (counters, transport, and the
// PSI-freshness timestamps), never these maps directly. The per-packet hot path
// (continuity, RTP, atomic counters) is therefore lock-free by construction.
type Parser struct {
	stats *Stats

	lastCC  map[uint16]uint8 // pid -> last continuity_counter seen with payload
	dupSeen map[uint16]bool  // pid -> a duplicate CC has already been observed (TR 101 290: one is legal)

	rtpInit bool
	lastSeq uint16

	jitterInit bool
	prevArr    time.Time
	prevTS     uint32
	jitter     float64 // RFC 3550 interarrival jitter, seconds

	// Inter-arrival jitter, computed from kernel receive timestamps for every
	// transport (RTP jitter above needs media timestamps; UDP/TS has none). Gives
	// plain UDP streams a timing signal: prevGap is the previous datagram spacing,
	// arrJitter the EWMA of its variation, in seconds.
	arrInit   bool
	gapInit   bool
	prevArrAt time.Time
	prevGap   float64
	arrJitter float64

	// Table-tracking state, touched only on PUSI packets (cold path). pmtPIDs is
	// the set advertised by the latest valid PAT; lastPMT is each tracked PMT's
	// last-seen time. The oldest lastPMT is published to Stats so PromQL, not the
	// exporter, decides staleness.
	pmtPIDs map[uint16]bool
	lastPMT map[uint16]time.Time
}

// ResetLink clears the link-layer parse baseline (per-PID continuity and RTP
// sequence/jitter state) without touching PSI freshness. A Reader calls it on
// every socket reconnect: the new socket starts a fresh CC/RTP baseline, but the
// PAT/PMT last-seen timestamps must keep spanning the outage so a stale stream
// reads as stale (rather than resetting to "just seen") across the reconnect.
func (p *Parser) ResetLink() {
	clear(p.lastCC)
	clear(p.dupSeen)
	p.rtpInit = false
	p.jitterInit = false
	p.jitter = 0
	p.arrInit = false
	p.gapInit = false
	p.arrJitter = 0
}

// NewParser returns a parser writing into st.
func NewParser(st *Stats) *Parser {
	return &Parser{
		stats:   st,
		lastCC:  make(map[uint16]uint8),
		dupSeen: make(map[uint16]bool),
		pmtPIDs: make(map[uint16]bool),
		lastPMT: make(map[uint16]time.Time),
	}
}

// Feed processes one datagram observed at time now.
func (p *Parser) Feed(now time.Time, dg []byte) {
	p.stats.Datagrams.Add(1)
	p.stats.Bytes.Add(uint64(len(dg)))
	p.stats.SetLastPacketUnixNano(now.UnixNano())
	p.feedArrival(now)

	tr, off, hdr, ok := Detect(dg)
	if !ok {
		// Framing not recognized as UDP/TS or RTP/TS. Distinct from the
		// mid-datagram TS_sync_loss tracked in walkTS: this whole datagram could
		// not be classified, so none of it is parsed.
		p.stats.UndetectedDatagrams.Add(1)
		return
	}
	p.stats.SetTransport(tr)
	if tr == TransportRTP {
		p.feedRTP(now, hdr)
	}
	p.walkTS(now, dg[off:])
}

// feedArrival tracks inter-arrival jitter from kernel receive timestamps,
// independent of transport or framing so even a UDP stream (which has no media
// timestamp) gets a timing signal. It mirrors the RFC 3550 §6.4.1 EWMA but on
// the variation of datagram spacing rather than media-clock delay: the first
// datagram seeds arrival, the second seeds the gap, the third onward updates the
// jitter. Two datagrams in one burst read a small gap; a stall reads a large one.
func (p *Parser) feedArrival(now time.Time) {
	if !p.arrInit {
		p.arrInit = true
		p.prevArrAt = now
		return
	}
	gap := now.Sub(p.prevArrAt).Seconds()
	p.prevArrAt = now
	if !p.gapInit {
		p.gapInit = true
		p.prevGap = gap
		return
	}
	d := gap - p.prevGap
	if d < 0 {
		d = -d
	}
	p.prevGap = gap
	p.arrJitter += (d - p.arrJitter) / 16
	p.stats.SetArrivalJitterNanos(uint64(p.arrJitter * float64(time.Second)))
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

	// transport_error_indicator: an upstream demod flagged uncorrectable errors.
	// The packet's contents are unreliable, so count it and skip parsing rather
	// than let a corrupt header pollute per-PID continuity state.
	if pkt[1]&0x80 != 0 {
		p.stats.TransportErrors.Add(1)
		return
	}

	pid := uint16(pkt[1]&0x1f)<<8 | uint16(pkt[2])
	tsc := (pkt[3] >> 6) & 0x03
	afc := (pkt[3] >> 4) & 0x03
	cc := pkt[3] & 0x0f
	hasPayload := afc == 0x01 || afc == 0x03

	if tsc != 0 {
		p.stats.SetScrambled(true)
	}
	if pid == nullPID {
		p.stats.NullPackets.Add(1)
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

	if discontinuity {
		p.stats.Discontinuities.Add(1)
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

// checkTables records PAT/PMT freshness. PAT (PID 0) advertises every program's
// PMT PID; PMT packets on those PIDs refresh their own last-seen time. Section
// parsing is intentionally minimal — presence/freshness is what TR 101 290 P1
// needs — but the PAT program loop follows the real PSI byte layout so it works
// against broadcast tables, not just synthetic fixtures.
//
// The last-seen times are published to Stats as raw timestamps
// (pat/pmt_last_seen_timestamp_seconds); the exporter does NOT decide staleness.
// PromQL/alert rules compare against time(), so the timeout threshold lives in
// the rules, not the binary, and a stale table reads identically whether the
// stream is degraded or fully down.
//
// Every section is CRC_32-validated before its contents are trusted. The probe
// exists to watch impaired streams, so corrupt PAT/PMT packets are expected;
// without the check a single garbled PAT injects bogus PMT PIDs that then read
// stale forever and leak into the tracking maps. A failed CRC increments
// ts_crc_errors_total (TR 101 290 CRC_error) and the section is dropped. The
// PMT-PID set is rebuilt from each valid PAT, so a lineup change (or a prior bad
// insert) prunes stale PIDs instead of accumulating them.
//
// Assumes a single-section PAT/PMT carried within one TS packet (the SPTS/IPTV
// norm); a multi-packet section cannot be CRC-validated here and is skipped
// rather than trusted. PMT detection depends on a well-formed PAT advertising
// the PMT PID; PMT sections on PIDs not listed in the PAT are not tracked.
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
		p.stats.SetPATLastSeen(now.UnixNano())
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
				delete(p.lastPMT, id) // no longer advertised: stop tracking it
			}
		}
		p.pmtPIDs = next
		p.publishOldestPMT()
		return
	}
	p.lastPMT[pid] = now // isPMT: refresh freshness
	p.publishOldestPMT()
}

// publishOldestPMT stores the least-recently-seen tracked PMT's timestamp into
// Stats. The oldest is what a staleness check cares about: if the stalest PMT is
// fresh, all of them are. With no PMT tracked the timestamp is cleared to 0
// ("never seen"), so a stream advertising no programs does not read as stale.
func (p *Parser) publishOldestPMT() {
	var oldest int64
	for _, t := range p.lastPMT {
		if n := t.UnixNano(); oldest == 0 || n < oldest {
			oldest = n
		}
	}
	p.stats.SetPMTLastSeen(oldest)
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
