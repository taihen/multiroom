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

// A packet with transport_error_indicator set is counted and not parsed, so it
// cannot pollute continuity state.
func TestFeedTransportError(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	pkt := tsPacket(256, true, 0)
	pkt[1] |= 0x80 // transport_error_indicator
	p.Feed(epoch, udpDatagram(pkt))
	snap := st.Snapshot()
	if snap.TransportErrors != 1 {
		t.Errorf("TransportErrors = %d, want 1", snap.TransportErrors)
	}
	if snap.ContinuityErrors != 0 {
		t.Errorf("ContinuityErrors = %d, want 0 (TEI packet must not be parsed)", snap.ContinuityErrors)
	}
}

// Null-PID stuffing packets are counted separately and not treated as a stream.
func TestFeedNullPackets(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	p.Feed(epoch, udpDatagram(tsPacket(nullPID, true, 0), tsPacket(nullPID, true, 0)))
	if got := st.Snapshot().NullPackets; got != 2 {
		t.Errorf("NullPackets = %d, want 2", got)
	}
}

// The adaptation-field discontinuity_indicator is counted and suppresses the
// continuity error it explains.
func TestFeedDiscontinuity(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	// Seed CC=0, then jump to CC=5 but mark the jump as a signalled discontinuity.
	disc := tsPacket(256, true, 5)
	disc[3] = (0x03 << 4) | 5 // adaptation + payload
	disc[4] = 1               // adaptation_field_length
	disc[5] = 0x80            // discontinuity_indicator
	feedPackets(p, tsPacket(256, true, 0))
	p.Feed(epoch, udpDatagram(disc))
	snap := st.Snapshot()
	if snap.Discontinuities != 1 {
		t.Errorf("Discontinuities = %d, want 1", snap.Discontinuities)
	}
	if snap.ContinuityErrors != 0 {
		t.Errorf("ContinuityErrors = %d, want 0 (signalled discontinuity suppresses the error)", snap.ContinuityErrors)
	}
	if snap.LostTSPacketsEst != 0 {
		t.Errorf("LostTSPacketsEst = %d, want 0 (signalled discontinuities suppress the loss estimate too)", snap.LostTSPacketsEst)
	}
}

// Inter-arrival jitter is produced for plain UDP (no media timestamps) once
// enough datagrams have arrived, and varying gaps yield a non-zero EWMA.
func TestFeedArrivalJitter(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	// Uneven spacing: 10ms, 50ms, 10ms — the variation must register.
	p.Feed(epoch, udpDatagram(tsPacket(256, true, 0)))
	p.Feed(epoch.Add(10*time.Millisecond), udpDatagram(tsPacket(256, true, 1)))
	p.Feed(epoch.Add(60*time.Millisecond), udpDatagram(tsPacket(256, true, 2)))
	p.Feed(epoch.Add(70*time.Millisecond), udpDatagram(tsPacket(256, true, 3)))
	if got := st.Snapshot().ArrivalJitterNanos; got == 0 {
		t.Error("ArrivalJitterNanos = 0, want > 0 for uneven arrival spacing")
	}
}

// A backward clock step (NTP adjusting CLOCK_REALTIME) must not inflate arrival
// jitter: the negative interval is dropped and re-seeded, leaving the EWMA intact.
func TestFeedArrivalJitterIgnoresClockStepBack(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	p.Feed(epoch, udpDatagram(tsPacket(256, true, 0)))
	p.Feed(epoch.Add(10*time.Millisecond), udpDatagram(tsPacket(256, true, 1)))
	p.Feed(epoch.Add(50*time.Millisecond), udpDatagram(tsPacket(256, true, 2)))
	before := st.Snapshot().ArrivalJitterNanos
	if before == 0 {
		t.Fatal("expected non-zero arrival jitter to have built up")
	}
	// Clock jumps backwards by 30ms: the negative gap must be dropped.
	p.Feed(epoch.Add(20*time.Millisecond), udpDatagram(tsPacket(256, true, 3)))
	if got := st.Snapshot().ArrivalJitterNanos; got != before {
		t.Errorf("ArrivalJitterNanos = %d after backward clock step, want unchanged %d", got, before)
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
