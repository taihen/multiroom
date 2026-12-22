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

func TestSetMDIPublishesAndMarksSeen(t *testing.T) {
	st := &Stats{}
	if st.Snapshot().MDISeen {
		t.Fatal("MDISeen must start false")
	}
	st.SetMDI(10_000_000, 3000) // DF 10ms, MLR 3 pkts/s
	snap := st.Snapshot()
	if !snap.MDISeen {
		t.Error("MDISeen = false after SetMDI, want true")
	}
	if snap.MDIDFNanos != 10_000_000 {
		t.Errorf("MDIDFNanos = %d, want 10000000", snap.MDIDFNanos)
	}
	if snap.MDIMLRMilli != 3000 {
		t.Errorf("MDIMLRMilli = %d, want 3000", snap.MDIMLRMilli)
	}
}

func TestLostTSPacketsEstInSnapshot(t *testing.T) {
	st := &Stats{}
	st.LostTSPacketsEst.Add(3)
	if got := st.Snapshot().LostTSPacketsEst; got != 3 {
		t.Errorf("LostTSPacketsEst = %d, want 3", got)
	}
}
