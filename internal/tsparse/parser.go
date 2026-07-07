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

	// PSI section reassembly, keyed by PID (PAT 0 and advertised PMT PIDs). A
	// pay-TV PMT with CA descriptors routinely exceeds one 188-byte TS packet, so
	// sections are accumulated across packets until section_length bytes are held,
	// then validated and parsed. Without this a multi-packet PMT is never seen and
	// its freshness ages forever.
	psi map[uint16]*psiSection

	// MDI (RFC 4445) window state; see mdi.go. mdiLostTS accumulates the same
	// CC-gap packet estimate as Stats.LostTSPacketsEst, scoped to the window.
	mdiStart    time.Time
	mdiArrivals []mdiArrival
	mdiLostTS   uint64
}

// psiSection accumulates one PSI section's bytes (from table_id) across the TS
// packets that carry it. target is the full section length (3 + section_length)
// once known, 0 while still reading the length field.
type psiSection struct {
	buf    []byte
	target int
}

// maxPSISection bounds a reassembly buffer. section_length is 12 bits (≤4093),
// but PAT/PMT stay far below this; the cap guards against a crafted length.
const maxPSISection = 4096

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
	clear(p.psi) // drop any half-assembled section across the reconnect
	// Drop the in-flight MDI window: its arrivals would span the outage and
	// poison the next DF. The published gauges keep the last closed window.
	p.mdiStart = time.Time{}
	p.mdiArrivals = p.mdiArrivals[:0]
	p.mdiLostTS = 0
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
		psi:            make(map[uint16]*psiSection),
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
	// MDI media bytes: complete TS packets only. Drops the RTP header and any
	// partial trailing bytes (which walkTS flags as sync loss anyway). Blocks
	// past a mid-datagram sync loss stay counted even though walkTS skips them:
	// those bytes did arrive, and one corrupt window's rate being marginally
	// optimistic beats undercounting delivered media.
	p.feedMDI(now, (len(dg)-off)/TSPacketSize*TSPacketSize)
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
	// PAT (PID 0) and advertised PMT PIDs carry PSI sections that may span several
	// TS packets; route them to the reassembler. Other PIDs are never PSI.
	if pid == 0x0000 || p.pmtPIDs[pid] {
		p.assemblePSI(now, pid, pkt)
	}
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
		// Gap size is the lost-packet estimate: how many CC steps went missing
		// (mod 16, so a burst >15 on one PID undercounts). ContinuityErrors
		// counts events; this counts packets, which is what MLR needs.
		lost := uint64((cc - expected) & 0x0f)
		p.stats.LostTSPacketsEst.Add(lost)
		p.mdiLostTS += lost
		p.dupSeen[pid] = false
		p.lastCC[pid] = cc
	}
}

// assemblePSI reassembles a PAT/PMT section, which may span several TS packets
// (a pay-TV PMT with CA descriptors routinely exceeds one 188-byte packet), and
// hands each complete, length-bounded section to parseSection. Called only for
// PID 0 and advertised PMT PIDs.
//
// A PUSI packet starts a fresh section at pointer_field; continuation packets
// (PUSI clear) append payload. Once section_length is known the section is held
// until that many bytes arrive. A crafted/garbled length is bounded by
// maxPSISection. The buffer is dropped on a socket reconnect (ResetLink) so a
// half-assembled section never straddles the gap.
func (p *Parser) assemblePSI(now time.Time, pid uint16, pkt []byte) {
	afc := (pkt[3] >> 4) & 0x03
	if afc == 0x00 || afc == 0x02 {
		return // no payload to carry section bytes
	}
	payStart := 4
	if afc == 0x03 { // adaptation field precedes the payload
		payStart = 5 + int(pkt[4])
		if payStart >= len(pkt) {
			return
		}
	}
	data := pkt[payStart:]
	pusi := pkt[1]&0x40 != 0

	a := p.psi[pid]
	if pusi {
		if len(data) < 1 {
			return
		}
		start := 1 + int(data[0]) // skip pointer_field to the section start
		if start >= len(data) {
			return
		}
		a = &psiSection{}
		p.psi[pid] = a
		a.buf = append(a.buf, data[start:]...)
	} else {
		if a == nil {
			return // continuation with no section in progress
		}
		a.buf = append(a.buf, data...)
	}

	if a.target == 0 {
		if len(a.buf) < 3 {
			return // section_length not yet present
		}
		secLen := int(a.buf[1]&0x0f)<<8 | int(a.buf[2])
		if secLen < 4 || 3+secLen > maxPSISection {
			p.psi[pid] = nil // invalid length: abandon this section
			return
		}
		a.target = 3 + secLen
	}
	if len(a.buf) < a.target {
		return // more packets needed
	}
	section := a.buf[:a.target]
	p.psi[pid] = nil
	p.parseSection(now, pid, section)
}

// parseSection validates and parses a complete PSI section. section[0] is the
// table_id and the final 4 bytes are the CRC_32. Only PAT (PID 0) and PMT (an
// advertised PID) are handled; any other section is ignored without touching the
// CRC counter (a PES start misrouted here must not count as a CRC error).
//
// Freshness is published as raw timestamps (pat/pmt_last_seen_timestamp_seconds);
// staleness is decided by PromQL, not the binary. Each section is CRC_32-checked
// before its contents are trusted — corrupt tables are expected on an impaired
// stream, so a failed CRC increments ts_crc_errors_total and the section is
// dropped. The PMT-PID set is rebuilt from each valid PAT, pruning a dropped
// program's PMT and its components.
func (p *Parser) parseSection(now time.Time, pid uint16, section []byte) {
	tableID := section[0]
	isPAT := pid == 0x0000 && tableID == 0x00
	isPMT := tableID == 0x02 && p.pmtPIDs[pid]
	if !isPAT && !isPMT {
		return
	}
	if mpegCRC32(section) != 0 {
		p.stats.CRCErrors.Add(1)
		return
	}

	if isPAT {
		p.stats.SetPATLastSeen(now.UnixNano())
		// Program entries are 4 bytes each from offset 8, ending before the 4-byte
		// CRC_32: program_number (2B) + program_map_PID (13 bits of the next 2B).
		next := make(map[uint16]bool)
		for i := 8; i+4 <= len(section)-4; i += 4 {
			programNumber := uint16(section[i])<<8 | uint16(section[i+1])
			if programNumber == 0 {
				continue // network_PID (NIT), not a PMT
			}
			pmtPID := uint16(section[i+2]&0x1f)<<8 | uint16(section[i+3])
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
	p.parsePMTComponents(now, pid, section)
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
// rebuilds the set of components owned by this PMT PID. section[0] is the table_id
// and the section is already CRC-checked. Layout: +3..+4 program_number, +5
// version, +6/+7 section numbers, +8..+9 PCR_PID, +10..+11 program_info_length,
// then program-info descriptors, then the ES loop of {stream_type(1),
// elementary_PID(13), ES_info_length(12), descriptors} up to the 4-byte CRC. Only
// video/audio PIDs are tracked — these are what go silent on a black-screen fault.
func (p *Parser) parsePMTComponents(now time.Time, pmtPID uint16, section []byte) {
	if len(section) < 12 {
		return
	}
	// PCR_PID (13 bits at +8..+9) drives P2 PCR timing. A change of source
	// (new PMT or program) re-baselines the jitter rather than spiking it.
	if pcrPID := uint16(section[8]&0x1f)<<8 | uint16(section[9]); pcrPID != p.pcrPID {
		p.pcrPID = pcrPID
		p.pcrInit = false
		p.pcrJitter = 0
	}
	progInfoLen := int(section[10]&0x0f)<<8 | int(section[11])
	i := 12 + progInfoLen
	esEnd := len(section) - 4 // stop before CRC_32

	// Rebuild: drop this PMT's prior components, then add the current ones. A
	// component that disappears here is pruned, so a removed PID stops counting.
	for es, owner := range p.componentOwner {
		if owner == pmtPID {
			delete(p.componentOwner, es)
		}
	}
	for i+5 <= esEnd {
		streamType := section[i]
		esPID := uint16(section[i+1]&0x1f)<<8 | uint16(section[i+2])
		esInfoLen := int(section[i+3]&0x0f)<<8 | int(section[i+4])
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
