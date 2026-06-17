package tsparse

import (
	"testing"
	"time"
)

// patPacket builds a PID-0 packet whose payload is a PAT listing one program
// mapped to the given PMT PID.
func patPacket(pmtPID uint16) []byte {
	p := tsPacket(0x0000, true, 0)
	p[1] |= 0x40 // PUSI
	i := 4
	p[i] = 0x00 // pointer_field
	i++
	p[i] = 0x00 // table_id = PAT
	// program_number (2) + reserved/PMT-PID (2) at fixed offset for the test.
	p[i+8] = byte(pmtPID >> 8)
	p[i+9] = byte(pmtPID & 0xff)
	return p
}

func pmtPacket(pmtPID uint16) []byte {
	p := tsPacket(pmtPID, true, 0)
	p[1] |= 0x40 // PUSI
	p[4] = 0x00  // pointer_field
	p[5] = 0x02  // table_id = PMT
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
