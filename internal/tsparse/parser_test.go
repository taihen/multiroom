package tsparse

import (
	"testing"
	"time"
)

var epoch = time.Unix(1_700_000_000, 0)

func TestFeedCountsPacketsAndBytes(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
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

// TestResetLinkPreservesPSIFreshness verifies ResetLink clears only the
// link-layer baseline: a reconnect must not touch the PAT/PMT last-seen
// timestamps (a stream stale before the reconnect must stay stale, not reset to
// "just seen"), and a fresh RTP sequence after reset must not be counted as loss.
func TestResetLinkPreservesPSIFreshness(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)

	p.Feed(epoch, udpDatagram(patPacket(0x0100)))
	p.Feed(epoch, udpDatagram(pmtPacket(0x0100)))
	patSeen := st.Snapshot().PATLastSeenUnixNano
	if patSeen != epoch.UnixNano() {
		t.Fatalf("PATLastSeen = %d, want %d", patSeen, epoch.UnixNano())
	}

	p.ResetLink() // simulate a socket reconnect

	// PSI freshness survives the reconnect: the timestamps are untouched, so a
	// stale table keeps reading stale across the gap.
	if got := st.Snapshot().PATLastSeenUnixNano; got != patSeen {
		t.Errorf("PATLastSeen = %d after ResetLink, want %d (freshness must survive reconnect)", got, patSeen)
	}

	// RTP baseline was cleared: the next packet seeds afresh, no spurious loss.
	p.Feed(epoch.Add(2*time.Second), rtpDatagram(5000, 0, tsPacket(256, true, 1)))
	if got := st.Snapshot().RTPLost; got != 0 {
		t.Errorf("RTPLost = %d after ResetLink re-seed, want 0", got)
	}
}

func TestFeedSyncLoss(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	// 200 bytes, not a multiple of 188, with no valid sync at start.
	bad := make([]byte, 200)
	p.Feed(epoch, bad)
	if st.Snapshot().SyncLoss == 0 {
		t.Error("expected SyncLoss > 0 for unaligned/garbage datagram")
	}
}

func TestFeedScramblingFlag(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	pkt := tsPacket(256, true, 0)
	pkt[3] |= 0x80 // transport_scrambling_control = 0b10
	p.Feed(epoch, udpDatagram(pkt))
	if !st.Snapshot().Scrambled {
		t.Error("Scrambled should be true when TSC bits set")
	}
}
