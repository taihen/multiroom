package tsparse

import (
	"testing"
	"time"
)

// patPacket builds a PID-0 packet whose payload is a spec-conformant PAT
// listing one program (program_number=1) mapped to the given PMT PID. The
// program_map_PID sits at the real PSI offset (entry bytes +2..+3), NOT where
// program_number lives, so this fixture exercises the wire layout.
func patPacket(pmtPID uint16) []byte {
	return patPacketPrograms(map[uint16]uint16{1: pmtPID})
}

// finalizeSection writes section_length and a valid MPEG CRC_32 so the section
// passes the parser's CRC check. tidIdx is the table_id offset; bodyLen is the
// number of body bytes between the length field and the trailing 4-byte CRC.
func finalizeSection(p []byte, tidIdx, bodyLen int) {
	secLen := bodyLen + 4 // body + CRC_32
	p[tidIdx+1] = 0xB0 | byte(secLen>>8&0x0f)
	p[tidIdx+2] = byte(secLen & 0xff)
	crcStart := tidIdx + 3 + bodyLen
	crc := mpegCRC32(p[tidIdx:crcStart])
	p[crcStart] = byte(crc >> 24)
	p[crcStart+1] = byte(crc >> 16)
	p[crcStart+2] = byte(crc >> 8)
	p[crcStart+3] = byte(crc)
}

// patPacketPrograms builds a PAT listing each program_number -> pmtPID mapping.
func patPacketPrograms(programs map[uint16]uint16) []byte {
	p := tsPacket(0x0000, true, 0)
	p[1] |= 0x40 // PUSI
	t := 5       // table_id index: 4-byte TS header + pointer_field (p[4]=0)
	p[4] = 0x00  // pointer_field
	p[t] = 0x00  // table_id = PAT
	i := t + 8
	for programNumber, pmtPID := range programs {
		p[i] = byte(programNumber >> 8)
		p[i+1] = byte(programNumber & 0xff)
		p[i+2] = 0xE0 | byte(pmtPID>>8&0x1f) // reserved bits set + PID hi
		p[i+3] = byte(pmtPID & 0xff)
		i += 4
	}
	// body = 5 PSI header bytes (tsid/version/section numbers) + 4 per program.
	finalizeSection(p, t, 5+4*len(programs))
	return p
}

func pmtPacket(pmtPID uint16) []byte {
	p := tsPacket(pmtPID, true, 0)
	p[1] |= 0x40 // PUSI
	p[4] = 0x00  // pointer_field
	p[5] = 0x02  // table_id = PMT
	// body = minimal PMT header (program_number, version/section numbers,
	// PCR_PID, program_info_length); contents are unparsed, only the CRC matters.
	finalizeSection(p, 5, 9)
	return p
}

// pmtPacketES builds a PMT advertising the given elementary PIDs in its ES loop
// (stream_type, elementary_PID, ES_info_length=0 each), with no PCR PID and no
// program-info descriptors, so it exercises the real ES-loop byte layout.
func pmtPacketES(pmtPID uint16, esPIDs ...uint16) []byte {
	p := tsPacket(pmtPID, true, 0)
	p[1] |= 0x40 // PUSI
	t := 5
	p[4] = 0x00          // pointer_field
	p[t] = 0x02          // table_id = PMT
	p[t+8] = 0xE0 | 0x1f // PCR_PID = 0x1FFF (none)
	p[t+9] = 0xff
	p[t+10] = 0xF0 // program_info_length = 0
	p[t+11] = 0x00
	i := t + 12
	for _, es := range esPIDs {
		p[i] = 0x1b // stream_type (H.264 video; value is not parsed)
		p[i+1] = 0xE0 | byte(es>>8&0x1f)
		p[i+2] = byte(es & 0xff)
		p[i+3] = 0xF0 // ES_info_length = 0
		p[i+4] = 0x00
		i += 5
	}
	finalizeSection(p, t, 9+5*len(esPIDs))
	return p
}

// pmtPacketESTyped builds a PMT whose ES loop carries explicit (stream_type, PID)
// entries, so a test can mix continuous (video/audio) and sparse (subtitle/data)
// components.
func pmtPacketESTyped(pmtPID uint16, entries ...[2]uint16) []byte {
	p := tsPacket(pmtPID, true, 0)
	p[1] |= 0x40
	t := 5
	p[4] = 0x00
	p[t] = 0x02
	p[t+8] = 0xE0 | 0x1f
	p[t+9] = 0xff
	p[t+10] = 0xF0
	p[t+11] = 0x00
	i := t + 12
	for _, e := range entries {
		p[i] = byte(e[0]) // stream_type
		p[i+1] = 0xE0 | byte(e[1]>>8&0x1f)
		p[i+2] = byte(e[1] & 0xff)
		p[i+3] = 0xF0
		p[i+4] = 0x00
		i += 5
	}
	finalizeSection(p, t, 9+5*len(entries))
	return p
}

// Sparse component PIDs (DVB subtitle/teletext, PES-private 0x06) are NOT tracked
// for liveness: they idle legitimately and would false-fire a timeout. Only the
// video/audio PIDs count. Mirrors the real TVN HD PMT (5 PIDs, only video+audio
// continuous) the live probe test surfaced.
func TestComponentSparsePIDsExcluded(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacketESTyped(0x0100,
		[2]uint16{0x1b, 0x0200}, // H.264 video  -> tracked
		[2]uint16{0x0f, 0x0210}, // AAC audio    -> tracked
		[2]uint16{0x06, 0x0220}, // DVB subtitle -> NOT tracked
		[2]uint16{0x05, 0x0230}, // private sect -> NOT tracked
	)))
	if got := st.Snapshot().ComponentsTracked; got != 2 {
		t.Errorf("ComponentsTracked = %d, want 2 (only video+audio, sparse PIDs excluded)", got)
	}
}

// pmtPacketPCR builds a PMT naming pcrPID as the PCR_PID and advertising it as a
// video elementary stream.
func pmtPacketPCR(pmtPID, pcrPID uint16) []byte {
	p := tsPacket(pmtPID, true, 0)
	p[1] |= 0x40
	t := 5
	p[4] = 0x00
	p[t] = 0x02
	p[t+8] = 0xE0 | byte(pcrPID>>8&0x1f) // PCR_PID
	p[t+9] = byte(pcrPID & 0xff)
	p[t+10] = 0xF0 // program_info_length = 0
	p[t+11] = 0x00
	p[t+12] = 0x1b // stream_type H.264 (video) for the PCR PID
	p[t+13] = 0xE0 | byte(pcrPID>>8&0x1f)
	p[t+14] = byte(pcrPID & 0xff)
	p[t+15] = 0xF0
	p[t+16] = 0x00
	finalizeSection(p, t, 9+5)
	return p
}

// pcrPacket builds a packet on pid carrying the given 27 MHz PCR in its
// adaptation field, optionally flagging a discontinuity.
func pcrPacket(pid uint16, pcr27MHz uint64, discontinuity bool) []byte {
	p := tsPacket(pid, true, 0)
	p[3] = (0x03 << 4) | (p[3] & 0x0f) // adaptation_field + payload
	p[4] = 7                           // adaptation_field_length: flags + 6 PCR bytes
	flags := byte(0x10)                // PCR_flag
	if discontinuity {
		flags |= 0x80
	}
	p[5] = flags
	base := pcr27MHz / 300
	ext := pcr27MHz % 300
	p[6] = byte(base >> 25)
	p[7] = byte(base >> 17)
	p[8] = byte(base >> 9)
	p[9] = byte(base >> 1)
	p[10] = byte((base&0x01)<<7) | 0x7e | byte((ext>>8)&0x01) // reserved bits set
	p[11] = byte(ext & 0xff)
	return p
}

// PCR drift registers when arrival spacing diverges from the PCR-clock spacing,
// and matched spacing keeps it near zero.
func TestPCRJitter(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	const pcrPID = 0x0200
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacketPCR(0x0100, pcrPID)))

	// 40 ms of PCR = 0.04 * 27e6 = 1_080_000 ticks.
	const step = 1_080_000
	pcr := uint64(10_000_000)
	// Baseline + a matched sample (arrival 40ms == PCR 40ms): jitter stays ~0.
	p.Feed(now.Add(40*time.Millisecond), udpDatagram(pcrPacket(pcrPID, pcr+step, false)))
	// Mismatched sample: arrival advances 80ms but PCR only 40ms -> 40ms drift.
	p.Feed(now.Add(120*time.Millisecond), udpDatagram(pcrPacket(pcrPID, pcr+2*step, false)))
	if got := st.Snapshot().PCRJitterNanos; got == 0 {
		t.Error("PCRJitterNanos = 0, want > 0 after arrival/PCR divergence")
	}
}

// A PCR gap over 100 ms is a TR 101 290 P2 PCR_repetition error.
func TestPCRRepetitionError(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	const pcrPID = 0x0200
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacketPCR(0x0100, pcrPID)))
	p.Feed(now, udpDatagram(pcrPacket(pcrPID, 10_000_000, false)))                           // baseline
	p.Feed(now.Add(150*time.Millisecond), udpDatagram(pcrPacket(pcrPID, 14_050_000, false))) // 150ms gap
	if got := st.Snapshot().PCRErrors; got != 1 {
		t.Errorf("PCRErrors = %d, want 1 (150ms > 100ms repetition limit)", got)
	}
}

// A signalled discontinuity re-baselines the PCR clock instead of spiking jitter.
func TestPCRDiscontinuityResets(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	const pcrPID = 0x0200
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacketPCR(0x0100, pcrPID)))
	p.Feed(now.Add(40*time.Millisecond), udpDatagram(pcrPacket(pcrPID, 1_080_000, false)))
	// Large PCR jump but flagged discontinuous: must reset, not register jitter.
	p.Feed(now.Add(80*time.Millisecond), udpDatagram(pcrPacket(pcrPID, 999_000_000, true)))
	if got := st.Snapshot().PCRJitterNanos; got != 0 {
		t.Errorf("PCRJitterNanos = %d, want 0 (discontinuity re-baselines)", got)
	}
}

// A PMT advertising elementary PIDs registers them, and a packet on a component
// PID refreshes its freshness; the oldest is published for PID_error.
func TestComponentLivenessTracked(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacketES(0x0100, 0x0200, 0x0210))) // video + audio
	if got := st.Snapshot().ComponentsTracked; got != 2 {
		t.Fatalf("ComponentsTracked = %d, want 2", got)
	}
	// Both seeded at `now`; refresh only the video PID. Oldest then stays at the
	// audio PID's seed time, so a silent audio PID still reads stale.
	p.Feed(now.Add(time.Second), udpDatagram(tsPacket(0x0200, true, 1)))
	if got := st.Snapshot().ComponentLastSeenUnixNano; got != now.UnixNano() {
		t.Errorf("ComponentOldestLastSeen = %d, want %d (audio PID 0x0210 still at seed)", got, now.UnixNano())
	}
	// Refresh the audio PID too: oldest advances.
	refresh := now.Add(2 * time.Second)
	p.Feed(refresh, udpDatagram(tsPacket(0x0210, true, 1)))
	if got := st.Snapshot().ComponentLastSeenUnixNano; got != now.Add(time.Second).UnixNano() {
		t.Errorf("ComponentOldestLastSeen = %d, want %d (video PID now oldest)", got, now.Add(time.Second).UnixNano())
	}
}

// A component dropped from the PMT is pruned, so it stops dragging the oldest
// timestamp and the tracked count falls.
func TestComponentRemovedFromPMTPruned(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacketES(0x0100, 0x0200, 0x0210)))
	// New PMT advertises only the video PID; audio 0x0210 is removed.
	p.Feed(now.Add(time.Second), udpDatagram(pmtPacketES(0x0100, 0x0200)))
	snap := st.Snapshot()
	if snap.ComponentsTracked != 1 {
		t.Errorf("ComponentsTracked = %d, want 1 (audio pruned)", snap.ComponentsTracked)
	}
}

// psiSectionPMT builds a full PMT section (table_id..CRC_32) with the given PCR
// PID and video/audio ES entries, padded with a program-info descriptor of padLen
// bytes so the section can be made larger than one TS packet.
func psiSectionPMT(pcrPID uint16, padLen int, esPIDs ...uint16) []byte {
	body := []byte{0x00, 0x01, 0xC1, 0x00, 0x00} // program_number, version/cur, section numbers
	body = append(body, 0xE0|byte(pcrPID>>8&0x1f), byte(pcrPID))
	body = append(body, 0xF0|byte(padLen>>8&0x0f), byte(padLen)) // program_info_length
	body = append(body, make([]byte, padLen)...)
	for _, es := range esPIDs {
		body = append(body, 0x1b, 0xE0|byte(es>>8&0x1f), byte(es), 0xF0, 0x00) // H.264 video
	}
	secLen := len(body) + 4 // body + CRC_32
	sec := []byte{0x02, 0xB0 | byte(secLen>>8&0x0f), byte(secLen)}
	sec = append(sec, body...)
	crc := mpegCRC32(sec)
	return append(sec, byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc))
}

// sectionToTSPackets frames a PSI section onto pid: first packet PUSI with
// pointer_field 0, the rest continuation, 184 payload bytes each, 0xFF stuffed.
func sectionToTSPackets(pid uint16, section []byte) [][]byte {
	payload := append([]byte{0x00}, section...) // pointer_field + section
	var pkts [][]byte
	for cc := uint8(0); len(payload) > 0; cc++ {
		pkt := make([]byte, TSPacketSize)
		pkt[0] = SyncByte
		pkt[1] = byte(pid >> 8 & 0x1f)
		if len(pkts) == 0 {
			pkt[1] |= 0x40 // PUSI on the first packet only
		}
		pkt[2] = byte(pid)
		pkt[3] = 0x10 | (cc & 0x0f) // payload only, advancing CC
		n := copy(pkt[4:], payload)
		for j := 4 + n; j < TSPacketSize; j++ {
			pkt[j] = 0xFF
		}
		payload = payload[n:]
		pkts = append(pkts, pkt)
	}
	return pkts
}

// A PMT whose section spans more than one TS packet (pay-TV with CA descriptors)
// must be reassembled, validated and parsed, otherwise its freshness ages
// forever and its components never register. Reproduces the Polsat HD field bug
// (228-byte PMT section, two packets).
func TestPMTMultiPacketReassembled(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))

	sec := psiSectionPMT(0x0200, 200, 0x0200, 0x0210) // padded so the section > 184B
	if len(sec) <= TSPacketSize-4 {
		t.Fatalf("fixture section %d bytes fits one packet; test would not exercise reassembly", len(sec))
	}
	pkts := sectionToTSPackets(0x0100, sec)
	if len(pkts) < 2 {
		t.Fatalf("expected a multi-packet PMT, got %d packets", len(pkts))
	}

	refresh := now.Add(time.Second)
	for _, pk := range pkts {
		p.Feed(refresh, udpDatagram(pk))
	}
	snap := st.Snapshot()
	if snap.PMTLastSeenUnixNano != refresh.UnixNano() {
		t.Errorf("PMTLastSeen = %d, want %d (multi-packet PMT not reassembled)", snap.PMTLastSeenUnixNano, refresh.UnixNano())
	}
	if snap.ComponentsTracked != 2 {
		t.Errorf("ComponentsTracked = %d, want 2 (ES loop of a spanning PMT not parsed)", snap.ComponentsTracked)
	}
	if snap.CRCErrors != 0 {
		t.Errorf("CRCErrors = %d, want 0 (reassembled section must validate)", snap.CRCErrors)
	}
}

func TestTablesSeenSetsFreshness(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacket(0x0100)))
	snap := st.Snapshot()
	if snap.PATLastSeenUnixNano != now.UnixNano() {
		t.Errorf("PATLastSeen = %d, want %d", snap.PATLastSeenUnixNano, now.UnixNano())
	}
	if snap.PMTLastSeenUnixNano != now.UnixNano() {
		t.Errorf("PMTLastSeen = %d, want %d", snap.PMTLastSeenUnixNano, now.UnixNano())
	}
}

// TestPATProgramNumberNotMistakenForPMTPID guards a regression: program_number
// (entry bytes +0..+1) must NOT be read as the PMT PID. program_number=1, real
// PMT PID=0x0100. A correct parser advances PMTLastSeen when 0x0100 refreshes; a
// parser that reads the PMT PID from program_number's offset would track 0x0001
// instead, never see 0x0100 refresh, and leave PMTLastSeen at the seed time.
func TestPATProgramNumberNotMistakenForPMTPID(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	refresh := now.Add(time.Second)
	p.Feed(refresh, udpDatagram(pmtPacket(0x0100)))
	if got := st.Snapshot().PMTLastSeenUnixNano; got != refresh.UnixNano() {
		t.Errorf("PMTLastSeen = %d, want %d (PMT PID read from program_number offset?)", got, refresh.UnixNano())
	}
}

// TestCorruptPATRejected guards the core fix: a PAT whose CRC_32 is wrong must
// be dropped, not trusted. A garbled PAT must not register a PMT PID (which
// would then read stale forever) and must instead count one ts_crc_error, while
// PAT/PMT freshness stays unset (never seen).
func TestCorruptPATRejected(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)

	pat := patPacket(0x0100)
	// Corrupt a byte inside the section body (the program entry at tidIdx+8=13),
	// not the trailing packet padding, so the stored CRC no longer matches.
	pat[13] ^= 0xFF

	p.Feed(now, udpDatagram(pat))

	snap := st.Snapshot()
	if snap.CRCErrors != 1 {
		t.Errorf("CRCErrors = %d, want 1", snap.CRCErrors)
	}
	if snap.PMTLastSeenUnixNano != 0 {
		t.Errorf("PMTLastSeen = %d, want 0 (corrupt PAT must not register a PMT PID)", snap.PMTLastSeenUnixNano)
	}
	if snap.PATLastSeenUnixNano != 0 {
		t.Errorf("PATLastSeen = %d, want 0 (corrupt PAT was never accepted)", snap.PATLastSeenUnixNano)
	}
}

// TestLineupChangePrunesStalePMT verifies the PMT-PID set is rebuilt from each
// valid PAT: once a program is dropped from the PAT, its old PMT PID must stop
// being tracked, otherwise its frozen last-seen time would drag the published
// "oldest PMT" timestamp down and read stale forever.
func TestLineupChangePrunesStalePMT(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)

	// Initial lineup advertises and refreshes PMT 0x0100.
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacket(0x0100)))

	// Lineup changes: PAT now advertises only 0x0200, which is kept fresh.
	last := now.Add(4 * time.Second)
	for _, dt := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second} {
		p.Feed(now.Add(dt), udpDatagram(patPacket(0x0200)))
		p.Feed(now.Add(dt), udpDatagram(pmtPacket(0x0200)))
	}

	// Oldest tracked PMT is now 0x0200 at its latest refresh; 0x0100 must be
	// pruned, not left dragging the oldest back toward `now`.
	if got := st.Snapshot().PMTLastSeenUnixNano; got != last.UnixNano() {
		t.Errorf("PMTLastSeen = %d, want %d (dropped PMT 0x0100 must be pruned)", got, last.UnixNano())
	}
}

// TestPMTLastSeenReportsOldest verifies an MPTS PAT registers all PMT PIDs and
// the published freshness is the OLDEST tracked PMT: refreshing only one program
// must NOT advance the timestamp past the stalest one.
func TestPMTLastSeenReportsOldest(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	now := time.Unix(1_700_000_000, 0)
	pat := patPacketPrograms(map[uint16]uint16{1: 0x0100, 2: 0x0200})
	p.Feed(now, udpDatagram(pat)) // seeds both 0x0100 and 0x0200 at `now`
	// refresh only the first PMT; 0x0200 stays at the seed time `now`.
	p.Feed(now.Add(time.Second), udpDatagram(pmtPacket(0x0100)))
	if got := st.Snapshot().PMTLastSeenUnixNano; got != now.UnixNano() {
		t.Errorf("PMTLastSeen = %d, want %d (oldest PMT 0x0200 still at seed time)", got, now.UnixNano())
	}
}
