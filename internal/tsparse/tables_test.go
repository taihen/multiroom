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

func TestTablesSeenNoError(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacket(0x0100)))
	p.Tick(now.Add(time.Second)) // within timeout
	snap := st.Snapshot()
	if snap.PATErrors != 0 || snap.PMTErrors != 0 {
		t.Errorf("errors = PAT %d PMT %d, want 0/0", snap.PATErrors, snap.PMTErrors)
	}
}

func TestPATTimeout(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Tick(now.Add(3 * time.Second)) // PAT not refreshed within 2s
	if st.Snapshot().PATErrors == 0 {
		t.Error("expected PATErrors > 0 after table_timeout")
	}
}

func TestPMTTimeout(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacket(0x0100)))
	// keep PAT fresh, let PMT go stale
	p.Feed(now.Add(time.Second), udpDatagram(patPacket(0x0100)))
	p.Tick(now.Add(3 * time.Second))
	if st.Snapshot().PMTErrors == 0 {
		t.Error("expected PMTErrors > 0 after PMT timeout")
	}
}

// TestPATProgramNumberNotMistakenForPMTPID guards the regression this commit
// fixes: program_number (entry bytes +0..+1) must NOT be read as the PMT PID.
// program_number=1, real PMT PID=0x0100. With both PAT and PMT kept fresh across
// the timeout window, a correct parser reports zero errors. A parser that reads
// the PMT PID from program_number's offset registers 0x0001 instead, never sees
// the real PMT on 0x0100 refresh, and times it out — which this test would catch.
func TestPATProgramNumberNotMistakenForPMTPID(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	// Keep PAT and the real PMT (0x0100) fresh past the 2s timeout.
	for _, dt := range []time.Duration{0, time.Second, 2 * time.Second, 3 * time.Second} {
		p.Feed(now.Add(dt), udpDatagram(patPacket(0x0100)))
		p.Feed(now.Add(dt), udpDatagram(pmtPacket(0x0100)))
	}
	p.Tick(now.Add(3 * time.Second))
	if snap := st.Snapshot(); snap.PMTErrors != 0 {
		t.Errorf("PMTErrors = %d, want 0 (PMT PID read from program_number offset?)", snap.PMTErrors)
	}
}

// TestCorruptPATRejected guards the core fix: a PAT whose CRC_32 is wrong must
// be dropped, not trusted. A garbled PAT must not register a PMT PID (which
// would then time out forever as a false ts_pmt_error), and must instead count
// one ts_crc_error.
func TestCorruptPATRejected(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)

	pat := patPacket(0x0100)
	// Corrupt a byte inside the section body (the program entry at tidIdx+8=13),
	// not the trailing packet padding, so the stored CRC no longer matches.
	pat[13] ^= 0xFF

	p.Feed(now, udpDatagram(pat))
	p.Tick(now.Add(3 * time.Second)) // well past table_timeout

	snap := st.Snapshot()
	if snap.CRCErrors != 1 {
		t.Errorf("CRCErrors = %d, want 1", snap.CRCErrors)
	}
	if snap.PMTErrors != 0 {
		t.Errorf("PMTErrors = %d, want 0 (corrupt PAT must not register a PMT PID)", snap.PMTErrors)
	}
	if snap.PATErrors != 0 {
		t.Errorf("PATErrors = %d, want 0 (corrupt PAT was never accepted, so patSeen stays false)", snap.PATErrors)
	}
}

// TestLineupChangePrunesStalePMT verifies the PMT-PID set is rebuilt from each
// valid PAT: once a program is dropped from the PAT, its old PMT PID must stop
// being timed out instead of producing false ts_pmt_errors forever.
func TestLineupChangePrunesStalePMT(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)

	// Initial lineup advertises and refreshes PMT 0x0100.
	p.Feed(now, udpDatagram(patPacket(0x0100)))
	p.Feed(now, udpDatagram(pmtPacket(0x0100)))

	// Lineup changes: PAT now advertises only 0x0200, which is kept fresh.
	for _, dt := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second} {
		p.Feed(now.Add(dt), udpDatagram(patPacket(0x0200)))
		p.Feed(now.Add(dt), udpDatagram(pmtPacket(0x0200)))
	}
	p.Tick(now.Add(4 * time.Second))

	if snap := st.Snapshot(); snap.PMTErrors != 0 {
		t.Errorf("PMTErrors = %d, want 0 (dropped PMT 0x0100 must be pruned, not timed out forever)", snap.PMTErrors)
	}
}

// TestPATMultiProgramTracksEveryPMT verifies an MPTS PAT registers all PMT PIDs,
// not just the first program entry.
func TestPATMultiProgramTracksEveryPMT(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	pat := patPacketPrograms(map[uint16]uint16{1: 0x0100, 2: 0x0200})
	p.Feed(now, udpDatagram(pat))
	// refresh only the first PMT; the second must time out.
	p.Feed(now.Add(time.Second), udpDatagram(pat))
	p.Feed(now.Add(time.Second), udpDatagram(pmtPacket(0x0100)))
	p.Tick(now.Add(3 * time.Second))
	if snap := st.Snapshot(); snap.PMTErrors == 0 {
		t.Error("expected PMTErrors > 0: second program PMT (0x0200) never refreshed")
	}
}
