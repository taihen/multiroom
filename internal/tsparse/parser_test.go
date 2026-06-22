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

// A whole datagram with no recognizable framing is an undetected datagram, NOT
// a TS_sync_loss: the two are tracked separately so framing health is observable.
func TestFeedUndetectedDatagram(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	bad := make([]byte, 200) // no valid sync at start, not UDP/TS or RTP/TS
	p.Feed(epoch, bad)
	snap := st.Snapshot()
	if snap.UndetectedDatagrams == 0 {
		t.Error("expected UndetectedDatagrams > 0 for unframed datagram")
	}
	if snap.SyncLoss != 0 {
		t.Errorf("SyncLoss = %d for unframed datagram, want 0 (counted as undetected)", snap.SyncLoss)
	}
}

// A datagram that frames cleanly (sync at 0 and 188) but then loses TS alignment
// mid-stream is a TS_sync_loss, not an undetected datagram.
func TestFeedSyncLoss(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	// Two aligned TS packets confirm framing, then a 188-byte run with no sync.
	dg := udpDatagram(tsPacket(256, true, 0), tsPacket(256, true, 1))
	dg = append(dg, make([]byte, TSPacketSize)...) // third "packet" lacks 0x47
	p.Feed(epoch, dg)
	snap := st.Snapshot()
	if snap.SyncLoss == 0 {
		t.Error("expected SyncLoss > 0 for mid-datagram misalignment")
	}
	if snap.UndetectedDatagrams != 0 {
		t.Errorf("UndetectedDatagrams = %d for framed datagram, want 0", snap.UndetectedDatagrams)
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
