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
// being tracked — otherwise its frozen last-seen time would drag the published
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
