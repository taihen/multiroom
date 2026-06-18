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

// TestTickBitrateDecaysWhenSilent is the property the central ticker relies on:
// once a stream stops delivering bytes (socket error / encoder off), a Tick with
// no intervening Feed must drive bitrate_bps to 0 rather than freeze it at the
// last value. This is what stops a dead channel from reporting full bitrate.
func TestTickBitrateDecaysWhenSilent(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)
	dg := udpDatagram(tsPacket(256, true, 0))

	p.Tick(epoch) // seed the bitrate window (no delta yet)
	p.Feed(epoch.Add(500*time.Millisecond), dg)
	p.Tick(epoch.Add(time.Second)) // one datagram in ~1s => bitrate > 0
	if st.Snapshot().BitrateBPS == 0 {
		t.Fatal("BitrateBPS = 0 after feeding a datagram, want > 0")
	}

	// Outage: tick again with no feed. Byte delta is 0, so bitrate must drop.
	p.Tick(epoch.Add(2 * time.Second))
	if got := st.Snapshot().BitrateBPS; got != 0 {
		t.Errorf("BitrateBPS = %d after silent tick, want 0", got)
	}
}

// TestResetLinkPreservesBitrateWindow verifies ResetLink clears only the
// link-layer baseline: a reconnect must not reset the byte-delta window (else
// bitrate would glitch), and a fresh RTP sequence after reset must not be
// counted as loss.
func TestResetLinkPreservesBitrateWindow(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, 2*time.Second)

	p.Tick(epoch)
	p.Feed(epoch.Add(500*time.Millisecond), udpDatagram(tsPacket(256, true, 0)))

	p.ResetLink() // simulate a socket reconnect mid-window

	// The bitrate window survives: the byte delta since the seed tick is intact.
	p.Tick(epoch.Add(time.Second))
	if st.Snapshot().BitrateBPS == 0 {
		t.Error("BitrateBPS = 0 after ResetLink, want bitrate window preserved")
	}

	// RTP baseline was cleared: the next packet seeds afresh, no spurious loss.
	p.Feed(epoch.Add(2*time.Second), rtpDatagram(5000, 0, tsPacket(256, true, 1)))
	if got := st.Snapshot().RTPLost; got != 0 {
		t.Errorf("RTPLost = %d after ResetLink re-seed, want 0", got)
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
