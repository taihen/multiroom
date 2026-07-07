package tsparse

import (
	"testing"
	"time"
)

func feedPackets(p *Parser, pkts ...[]byte) {
	for _, pkt := range pkts {
		p.Feed(time.Unix(1_700_000_000, 0), udpDatagram(pkt))
	}
}

func TestContinuityGoodSequence(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 0),
		tsPacket(256, true, 1),
		tsPacket(256, true, 2),
	)
	if got := st.Snapshot().ContinuityErrors; got != 0 {
		t.Errorf("ContinuityErrors = %d, want 0", got)
	}
}

func TestContinuityDiscontinuity(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 0),
		tsPacket(256, true, 1),
		tsPacket(256, true, 5), // jumped 2,3,4
	)
	if got := st.Snapshot().ContinuityErrors; got != 1 {
		t.Errorf("ContinuityErrors = %d, want 1", got)
	}
}

func TestContinuityWrapIsOK(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 15),
		tsPacket(256, true, 0), // legal wrap 15->0
	)
	if got := st.Snapshot().ContinuityErrors; got != 0 {
		t.Errorf("ContinuityErrors = %d, want 0 (wrap is legal)", got)
	}
}

func TestContinuityNoPayloadDoesNotIncrement(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 4),
		tsPacket(256, false, 4), // no payload: CC must stay 4, not an error
		tsPacket(256, true, 5),
	)
	if got := st.Snapshot().ContinuityErrors; got != 0 {
		t.Errorf("ContinuityErrors = %d, want 0", got)
	}
}

func TestContinuityDuplicateAllowed(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 4),
		tsPacket(256, true, 4), // one legal duplicate
		tsPacket(256, true, 5),
	)
	if got := st.Snapshot().ContinuityErrors; got != 0 {
		t.Errorf("ContinuityErrors = %d, want 0 (single duplicate legal)", got)
	}
}

func TestContinuitySecondDuplicateIsError(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 4),
		tsPacket(256, true, 4), // 1st duplicate: legal
		tsPacket(256, true, 4), // 2nd duplicate: ERROR
	)
	if got := st.Snapshot().ContinuityErrors; got != 1 {
		t.Errorf("ContinuityErrors = %d, want 1 (second consecutive duplicate)", got)
	}
}

func TestContinuityLostPacketEstimate(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 0),
		tsPacket(256, true, 1),
		tsPacket(256, true, 5), // 2,3,4 lost
	)
	snap := st.Snapshot()
	if snap.ContinuityErrors != 1 {
		t.Errorf("ContinuityErrors = %d, want 1 (one gap event)", snap.ContinuityErrors)
	}
	if snap.LostTSPacketsEst != 3 {
		t.Errorf("LostTSPacketsEst = %d, want 3 (packets 2,3,4)", snap.LostTSPacketsEst)
	}
}

func TestContinuityLostPacketEstimateWraps(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 14),
		tsPacket(256, true, 2), // expected 15; 15,0,1 lost across the mod-16 wrap
	)
	if got := st.Snapshot().LostTSPacketsEst; got != 3 {
		t.Errorf("LostTSPacketsEst = %d, want 3 (wrap-safe gap)", got)
	}
}

// A no-payload packet must repeat the last CC (expected == last). If its CC
// jumps anyway, the gap estimate degenerates to (cc - last) mod 16 — still the
// count of payload packets whose CC steps were never seen.
func TestContinuityNoPayloadJumpEstimatesLoss(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 4),
		tsPacket(256, false, 7), // no payload: expected CC stays 4, got 7
	)
	snap := st.Snapshot()
	if snap.ContinuityErrors != 1 {
		t.Errorf("ContinuityErrors = %d, want 1", snap.ContinuityErrors)
	}
	if snap.LostTSPacketsEst != 3 {
		t.Errorf("LostTSPacketsEst = %d, want 3 ((7-4) mod 16)", snap.LostTSPacketsEst)
	}
}

func TestContinuityDuplicateAddsNoLostEstimate(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	feedPackets(p,
		tsPacket(256, true, 4),
		tsPacket(256, true, 4),
		tsPacket(256, true, 4), // 2nd duplicate: an error, but nothing was lost
	)
	if got := st.Snapshot().LostTSPacketsEst; got != 0 {
		t.Errorf("LostTSPacketsEst = %d, want 0 (duplicates are not loss)", got)
	}
}
