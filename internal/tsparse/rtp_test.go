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
