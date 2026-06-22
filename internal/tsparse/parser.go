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

	// Component (elementary-stream) liveness. componentOwner maps each PID a PMT
	// advertises to the PMT PID that advertised it (so an MPTS PMT refresh rebuilds
	// only its own components, and a pruned PMT drops its components too).
	// lastComponent is each tracked PID's last-seen time; the oldest is published
	// for TR 101 290 PID_error.
	componentOwner map[uint16]uint16
	lastComponent  map[uint16]time.Time

	// PCR clock tracking (TR 101 290 P2). pcrPID is the PCR-carrying PID the latest
	// PMT names (nullPID = none yet). The jitter is the EWMA drift between the PCR
	// clock (27 MHz) and kernel arrival times; pcrInit/prevPCR/prevPCRArr hold the
	// baseline. Reset on a signalled discontinuity or an unflagged PCR jump.
	pcrPID     uint16
	pcrInit    bool
	prevPCR    uint64
	prevPCRArr time.Time
	pcrJitter  float64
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
	p.pcrInit = false
	p.pcrJitter = 0
}

// NewParser returns a parser writing into st.
func NewParser(st *Stats) *Parser {
	return &Parser{
		stats:          st,
		lastCC:         make(map[uint16]uint8),
		dupSeen:        make(map[uint16]bool),
		pmtPIDs:        make(map[uint16]bool),
		lastPMT:        make(map[uint16]time.Time),
		componentOwner: make(map[uint16]uint16),
		lastComponent:  make(map[uint16]time.Time),
		pcrPID:         nullPID, // none until a PMT names one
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
	if gap < 0 {
		// Clock stepped backwards (kernel timestamps are CLOCK_REALTIME, which NTP
		// can adjust): drop this interval and re-seed rather than feed a negative
		// gap that would inflate the EWMA.
		p.gapInit = false
		return
	}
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
	if pid == p.pcrPID {
		p.maybeFeedPCR(now, afc, pkt)
	}
	// PID_error liveness: any packet on an advertised elementary PID refreshes
	// that component's last-seen time. Cheap map lookup; the tracked set is tiny.
	if _, tracked := p.componentOwner[pid]; tracked {
		p.lastComponent[pid] = now
		p.publishComponents()
	}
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
				delete(p.lastPMT, id)  // no longer advertised: stop tracking it
				p.dropComponentsOf(id) // and its elementary streams
			}
		}
		p.pmtPIDs = next
		p.publishOldestPMT()
		return
	}
	// isPMT: refresh PMT freshness and rebuild this PMT's component set.
	p.lastPMT[pid] = now
	p.publishOldestPMT()
	p.parsePMTComponents(now, pid, pkt, tidIdx, secEnd)
}

// dropComponentsOf removes every component advertised by pmtPID from tracking,
// used when a PAT lineup change prunes that PMT.
func (p *Parser) dropComponentsOf(pmtPID uint16) {
	for es, owner := range p.componentOwner {
		if owner == pmtPID {
			delete(p.componentOwner, es)
			delete(p.lastComponent, es)
		}
	}
	p.publishComponents()
}

// parsePMTComponents walks the validated PMT section's elementary-stream loop and
// rebuilds the set of components owned by this PMT PID. The section is already
// CRC-checked by the caller, so the bytes are trusted. Layout from tidIdx
// (table_id): +3..+4 program_number, +5 version, +6/+7 section numbers, +8..+9
// PCR_PID, +10..+11 program_info_length, then program-info descriptors, then the
// ES loop of {stream_type(1), elementary_PID(13), ES_info_length(12), descriptors}
// up to the 4-byte CRC. Only the elementary PIDs (video/audio/data) are tracked —
// these are what go silent on a black/silent-screen fault.
func (p *Parser) parsePMTComponents(now time.Time, pmtPID uint16, pkt []byte, tidIdx, secEnd int) {
	if tidIdx+12 > len(pkt) {
		return
	}
	// PCR_PID (13 bits at +8..+9) drives P2 PCR timing. A change of source
	// (new PMT or program) re-baselines the jitter rather than spiking it.
	if pcrPID := uint16(pkt[tidIdx+8]&0x1f)<<8 | uint16(pkt[tidIdx+9]); pcrPID != p.pcrPID {
		p.pcrPID = pcrPID
		p.pcrInit = false
		p.pcrJitter = 0
	}
	progInfoLen := int(pkt[tidIdx+10]&0x0f)<<8 | int(pkt[tidIdx+11])
	i := tidIdx + 12 + progInfoLen
	esEnd := secEnd - 4 // stop before CRC_32

	// Rebuild: drop this PMT's prior components, then add the current ones. A
	// component that disappears here is pruned, so a removed PID stops counting.
	for es, owner := range p.componentOwner {
		if owner == pmtPID {
			delete(p.componentOwner, es)
		}
	}
	for i+5 <= esEnd {
		streamType := pkt[i]
		esPID := uint16(pkt[i+1]&0x1f)<<8 | uint16(pkt[i+2])
		esInfoLen := int(pkt[i+3]&0x0f)<<8 | int(pkt[i+4])
		i += 5 + esInfoLen
		// Only video/audio are continuous; subtitle/teletext/data PIDs (carried as
		// PES-private stream_type 0x06 etc.) legitimately idle for seconds-to-
		// minutes, so tracking them would false-fire a liveness timeout. Video
		// going silent is the black-screen signal that matters.
		if !isContinuousStreamType(streamType) {
			continue
		}
		p.componentOwner[esPID] = pmtPID
		if _, ok := p.lastComponent[esPID]; !ok {
			p.lastComponent[esPID] = now // seed so a newly advertised PID isn't instantly stale
		}
	}
	// Prune last-seen entries no longer owned by any PMT.
	for es := range p.lastComponent {
		if _, ok := p.componentOwner[es]; !ok {
			delete(p.lastComponent, es)
		}
	}
	p.publishComponents()
}

// isContinuousStreamType reports whether a PMT stream_type denotes a video or
// audio elementary stream — the components that flow continuously and whose
// silence means a black or silent picture. Subtitle/teletext/data and the
// ambiguous PES-private type 0x06 (DVB subtitles, teletext, sometimes AC-3) are
// excluded because they can idle legitimately; a 0x06 AC-3-only channel is not
// tracked for audio, but its video PID still catches a black screen.
func isContinuousStreamType(st byte) bool {
	switch st {
	case 0x01, 0x02, 0x10, 0x1b, 0x24, 0x27: // video: MPEG-1/2, MPEG-4, H.264, HEVC
		return true
	case 0x03, 0x04, 0x0f, 0x11, 0x1c, 0x81, 0x87: // audio: MPEG-1/2, AAC, MPEG-4, AC-3, E-AC-3
		return true
	}
	return false
}

// publishComponents stores the oldest tracked component's last-seen time and the
// tracked-component count into Stats. Oldest is what a staleness check needs; the
// count surfaces a PID vanishing from the PMT. 0 timestamp means none tracked.
func (p *Parser) publishComponents() {
	var oldest int64
	for _, t := range p.lastComponent {
		if n := t.UnixNano(); oldest == 0 || n < oldest {
			oldest = n
		}
	}
	p.stats.SetComponentLastSeen(oldest)
	p.stats.SetComponentsTracked(int64(len(p.lastComponent)))
}

const (
	pcrClockHz      = 27_000_000 // PCR is a 27 MHz clock (90 kHz base x 300 + 9-bit extension)
	pcrMaxRepetSec  = 0.1        // TR 101 290 P2: PCRs must repeat at least every 100 ms
	pcrMaxNormalSec = 1.0        // a PCR delta beyond this is a reset, not jitter — re-baseline
)

// maybeFeedPCR extracts the Program Clock Reference from a packet on the PCR_PID
// and feeds the timing model. The PCR sits in the adaptation field: pkt[4] is its
// length, pkt[5] the flags (PCR_flag 0x10, discontinuity_indicator 0x80), and
// pkt[6..11] the 33-bit base (90 kHz) plus 9-bit extension that combine into a
// 42-bit 27 MHz reference.
func (p *Parser) maybeFeedPCR(now time.Time, afc uint8, pkt []byte) {
	if afc != 0x02 && afc != 0x03 { // no adaptation field
		return
	}
	if len(pkt) < 12 || pkt[4] < 7 { // need flags + 6 PCR bytes
		return
	}
	flags := pkt[5]
	if flags&0x10 == 0 { // PCR_flag clear
		return
	}
	base := uint64(pkt[6])<<25 | uint64(pkt[7])<<17 | uint64(pkt[8])<<9 |
		uint64(pkt[9])<<1 | uint64(pkt[10])>>7
	ext := uint64(pkt[10]&0x01)<<8 | uint64(pkt[11])
	p.feedPCR(now, base*300+ext, flags&0x80 != 0)
}

// feedPCR measures the drift between the encoder's PCR clock and the kernel
// arrival clock (TR 101 290 P2). It mirrors the RFC 3550 jitter EWMA using the
// PCR as the media timestamp, and separately flags PCR_repetition errors (gaps
// over 100 ms). A signalled discontinuity or an out-of-range PCR delta (encoder
// reset, 42-bit wrap) re-baselines instead of registering a spurious spike.
func (p *Parser) feedPCR(now time.Time, pcr uint64, discontinuity bool) {
	if !p.pcrInit || discontinuity {
		p.pcrInit = true
		p.prevPCR = pcr
		p.prevPCRArr = now
		p.pcrJitter = 0
		return
	}

	arrDeltaSec := now.Sub(p.prevPCRArr).Seconds()
	if arrDeltaSec < 0 {
		// Clock stepped backwards (CLOCK_REALTIME / NTP): re-baseline instead of
		// counting a spurious repetition error or spiking the jitter.
		p.prevPCR = pcr
		p.prevPCRArr = now
		p.pcrJitter = 0
		return
	}
	if arrDeltaSec > pcrMaxRepetSec {
		p.stats.PCRErrors.Add(1)
	}

	pcrDeltaSec := float64(int64(pcr)-int64(p.prevPCR)) / pcrClockHz
	p.prevPCR = pcr
	p.prevPCRArr = now
	if pcrDeltaSec < 0 || pcrDeltaSec > pcrMaxNormalSec {
		p.pcrJitter = 0 // reset, encoder discontinuity not flagged or clock wrap
		return
	}

	d := arrDeltaSec - pcrDeltaSec
	if d < 0 {
		d = -d
	}
	p.pcrJitter += (d - p.pcrJitter) / 16
	p.stats.SetPCRJitterNanos(uint64(p.pcrJitter * float64(time.Second)))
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

	// RFC 3550 §6.4.1 interarrival jitter, kept in seconds. A backward clock step
	// (CLOCK_REALTIME / NTP) yields a negative arrival delta; skip that sample so
	// it does not spike the EWMA, but still advance the baseline below.
	if p.jitterInit {
		if arrivalSec := now.Sub(p.prevArr).Seconds(); arrivalSec >= 0 {
			tsDeltaSec := float64(int32(hdr.Timestamp-p.prevTS)) / rtpClockHz
			d := arrivalSec - tsDeltaSec
			if d < 0 {
				d = -d
			}
			p.jitter += (d - p.jitter) / 16
			p.stats.SetRTPJitterNanos(uint64(p.jitter * float64(time.Second)))
		}
	}
	p.jitterInit = true
	p.prevArr = now
	p.prevTS = hdr.Timestamp
}
