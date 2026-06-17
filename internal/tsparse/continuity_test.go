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
	p := NewParser(st, 2*time.Second)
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
	p := NewParser(st, 2*time.Second)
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
	p := NewParser(st, 2*time.Second)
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
	p := NewParser(st, 2*time.Second)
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
	p := NewParser(st, 2*time.Second)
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
	p := NewParser(st, 2*time.Second)
	feedPackets(p,
		tsPacket(256, true, 4),
		tsPacket(256, true, 4), // 1st duplicate: legal
		tsPacket(256, true, 4), // 2nd duplicate: ERROR
	)
	if got := st.Snapshot().ContinuityErrors; got != 1 {
		t.Errorf("ContinuityErrors = %d, want 1 (second consecutive duplicate)", got)
	}
}
