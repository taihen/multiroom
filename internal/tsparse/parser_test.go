package tsparse

import (
	"testing"
	"time"
)

var epoch = time.Unix(1_700_000_000, 0)

func TestFeedCountsPacketsAndBytes(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	dg := udpDatagram(tsPacket(256, true, 0), tsPacket(256, true, 1))
	p.Feed(epoch, dg)

	snap := st.Snapshot()
	if snap.Datagrams != 1 {
		t.Errorf("Datagrams = %d, want 1", snap.Datagrams)
	}
	if snap.TSPackets != 2 {
		t.Errorf("TSPackets = %d, want 2", snap.TSPackets)
	}
	if snap.Bytes != uint64(len(dg)) {
		t.Errorf("Bytes = %d, want %d", snap.Bytes, len(dg))
	}
	if snap.Transport != TransportUDP {
		t.Errorf("Transport = %v, want udp", snap.Transport)
	}
	if snap.LastPacketUnixNano != epoch.UnixNano() {
		t.Errorf("LastPacketUnixNano not set")
	}
}

func TestFeedSyncLoss(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	// 200 bytes, not a multiple of 188, with no valid sync at start.
	bad := make([]byte, 200)
	p.Feed(epoch, bad)
	if st.Snapshot().SyncLoss == 0 {
		t.Error("expected SyncLoss > 0 for unaligned/garbage datagram")
	}
}

func TestFeedScramblingFlag(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	pkt := tsPacket(256, true, 0)
	pkt[3] |= 0x80 // transport_scrambling_control = 0b10
	p.Feed(epoch, udpDatagram(pkt))
	if !st.Snapshot().Scrambled {
		t.Error("Scrambled should be true when TSC bits set")
	}
}
