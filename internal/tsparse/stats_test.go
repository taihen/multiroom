package tsparse

import "testing"

func TestStatsSnapshot(t *testing.T) {
	var s Stats
	s.Datagrams.Add(3)
	s.TSPackets.Add(21)
	s.ContinuityErrors.Add(2)
	s.SetScrambled(true)
	s.SetLastPacketUnixNano(12345)

	snap := s.Snapshot()
	if snap.Datagrams != 3 || snap.TSPackets != 21 || snap.ContinuityErrors != 2 {
		t.Fatalf("snapshot counters wrong: %+v", snap)
	}
	if !snap.Scrambled {
		t.Error("Scrambled should be true")
	}
	if snap.LastPacketUnixNano != 12345 {
		t.Errorf("LastPacketUnixNano = %d", snap.LastPacketUnixNano)
	}
}
