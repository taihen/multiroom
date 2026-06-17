package tsparse

import (
	"testing"
	"time"
)

func TestRTPLoss(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, rtpDatagram(100, 0, tsPacket(256, true, 0)))
	p.Feed(now, rtpDatagram(103, 0, tsPacket(256, true, 1))) // lost 101,102
	if got := st.Snapshot().RTPLost; got != 2 {
		t.Errorf("RTPLost = %d, want 2", got)
	}
}

func TestRTPReorder(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, rtpDatagram(100, 0, tsPacket(256, true, 0)))
	p.Feed(now, rtpDatagram(101, 0, tsPacket(256, true, 1)))
	p.Feed(now, rtpDatagram(100, 0, tsPacket(256, true, 0))) // seq went backwards
	snap := st.Snapshot()
	if snap.RTPReorder != 1 {
		t.Errorf("RTPReorder = %d, want 1", snap.RTPReorder)
	}
	if snap.RTPLost != 0 {
		t.Errorf("RTPLost = %d, want 0 (reorder is not loss)", snap.RTPLost)
	}
}

func TestRTPSequenceResetNoFalseLoss(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	// healthy at high seq, then encoder restarts to a low seq (big backward jump)
	p.Feed(now, rtpDatagram(40000, 0, tsPacket(256, true, 0)))
	p.Feed(now, rtpDatagram(40001, 3600, tsPacket(256, true, 1)))
	p.Feed(now, rtpDatagram(5, 0, tsPacket(256, true, 2)))    // reset (diff ~ -39996, beyond misorder)
	p.Feed(now, rtpDatagram(6, 3600, tsPacket(256, true, 3))) // continues cleanly from new baseline
	snap := st.Snapshot()
	if snap.RTPLost != 0 {
		t.Errorf("RTPLost = %d, want 0 after sequence reset", snap.RTPLost)
	}
	if snap.RTPReorder != 0 {
		t.Errorf("RTPReorder = %d, want 0 after sequence reset", snap.RTPReorder)
	}
}

func TestRTPLargeForwardJumpIsReset(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	now := time.Unix(1_700_000_000, 0)
	p.Feed(now, rtpDatagram(100, 0, tsPacket(256, true, 0)))
	p.Feed(now, rtpDatagram(50000, 0, tsPacket(256, true, 1))) // +49900, beyond dropout => reset, not 49899 lost
	if got := st.Snapshot().RTPLost; got != 0 {
		t.Errorf("RTPLost = %d, want 0 (huge forward jump treated as reset)", got)
	}
}

func TestRTPJitterPositive(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	base := time.Unix(1_700_000_000, 0)
	// RTP 90kHz clock: 90000 ticks == 1s of media. Arrivals are irregular.
	p.Feed(base, rtpDatagram(1, 0, tsPacket(256, true, 0)))
	p.Feed(base.Add(1200*time.Millisecond), rtpDatagram(2, 90000, tsPacket(256, true, 1)))
	p.Feed(base.Add(2100*time.Millisecond), rtpDatagram(3, 180000, tsPacket(256, true, 2)))
	if st.Snapshot().RTPJitterNanos == 0 {
		t.Error("expected non-zero jitter for irregular arrivals")
	}
}
