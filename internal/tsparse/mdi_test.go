package tsparse

import (
	"testing"
	"time"
)

// mdiFeedCBR feeds n datagrams of 7 sequential-CC TS packets on PID 256 at the
// given spacing, starting at base. 1316 media bytes per datagram.
func mdiFeedCBR(p *Parser, base time.Time, n int, spacing time.Duration) {
	cc := uint8(0)
	for i := 0; i < n; i++ {
		pkts := make([][]byte, 7)
		for j := range pkts {
			pkts[j] = tsPacket(256, true, cc)
			cc = (cc + 1) & 0x0f
		}
		p.Feed(base.Add(time.Duration(i)*spacing), udpDatagram(pkts...))
	}
}

func TestMDIPerfectCBRDFEqualsDatagramSpacing(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	base := time.Unix(1_700_000_000, 0)
	// 101 datagrams at 10ms: the 101st (t=1.00s) closes the 1s window, which
	// then holds 100 arrivals over exactly 1s (rate 131600 B/s).
	mdiFeedCBR(p, base, 101, 10*time.Millisecond)

	snap := st.Snapshot()
	if !snap.MDISeen {
		t.Fatal("MDI window should have been published")
	}
	// Perfectly paced CBR: the virtual buffer swings by exactly one datagram
	// (1316 B) draining at 131600 B/s -> DF = 10ms.
	df := time.Duration(snap.MDIDFNanos)
	if df < 9*time.Millisecond || df > 11*time.Millisecond {
		t.Errorf("DF = %v, want ~10ms", df)
	}
	if snap.MDIMLRMilli != 0 {
		t.Errorf("MLR = %d milli-pkts/s, want 0 (clean stream)", snap.MDIMLRMilli)
	}
}

func TestMDIBurstyArrivalRaisesDF(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	base := time.Unix(1_700_000_000, 0)
	cc := uint8(0)
	dg := func() []byte {
		pkts := make([][]byte, 7)
		for j := range pkts {
			pkts[j] = tsPacket(256, true, cc)
			cc = (cc + 1) & 0x0f
		}
		return udpDatagram(pkts...)
	}
	// Same average rate as the CBR test (100 dg/s) but delivered as
	// back-to-back pairs every 20ms: the virtual-buffer swing doubles.
	for i := 0; i < 50; i++ {
		at := base.Add(time.Duration(i) * 20 * time.Millisecond)
		p.Feed(at, dg())
		p.Feed(at, dg())
	}
	p.Feed(base.Add(time.Second), dg()) // closes the window
	df := time.Duration(st.Snapshot().MDIDFNanos)
	if df < 19*time.Millisecond || df > 21*time.Millisecond {
		t.Errorf("DF = %v, want ~20ms (two-datagram bursts)", df)
	}
}

func TestMDIMLRCountsCCGapPackets(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	base := time.Unix(1_700_000_000, 0)
	cc := uint8(0)
	for i := 0; i < 101; i++ {
		if i == 50 {
			cc = (cc + 3) & 0x0f // 3 packets vanish mid-window
		}
		pkts := make([][]byte, 7)
		for j := range pkts {
			pkts[j] = tsPacket(256, true, cc)
			cc = (cc + 1) & 0x0f
		}
		p.Feed(base.Add(time.Duration(i)*10*time.Millisecond), udpDatagram(pkts...))
	}
	snap := st.Snapshot()
	if snap.MDIMLRMilli != 3000 {
		t.Errorf("MLR = %d milli-pkts/s, want 3000 (3 packets over 1s)", snap.MDIMLRMilli)
	}
}

func TestMDISparseWindowDiscarded(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	base := time.Unix(1_700_000_000, 0)
	p.Feed(base, udpDatagram(tsPacket(256, true, 0)))
	// 5s gap: far past mdiMaxInterval. The stalled window must be discarded,
	// not published as a garbage DF/MLR sample.
	p.Feed(base.Add(5*time.Second), udpDatagram(tsPacket(256, true, 1)))
	if st.Snapshot().MDISeen {
		t.Error("sparse window must be discarded, not published")
	}
}

func TestMDIResetLinkClearsWindow(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	base := time.Unix(1_700_000_000, 0)
	mdiFeedCBR(p, base, 50, 10*time.Millisecond) // half a window, then reconnect
	p.ResetLink()
	// Post-reconnect data starts a fresh window: the pre-reset half must not
	// bleed in (its arrivals span the outage and would poison DF).
	mdiFeedCBR(p, base.Add(10*time.Second), 101, 10*time.Millisecond)
	snap := st.Snapshot()
	df := time.Duration(snap.MDIDFNanos)
	if df < 9*time.Millisecond || df > 11*time.Millisecond {
		t.Errorf("DF after ResetLink = %v, want ~10ms", df)
	}
	if snap.MDIMLRMilli != 0 {
		t.Errorf("MLR after ResetLink = %d, want 0 (CC baseline also reset)", snap.MDIMLRMilli)
	}
}

func TestMDIClockStepBackwardsResetsWindow(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
	base := time.Unix(1_700_000_000, 0)
	p.Feed(base, udpDatagram(tsPacket(256, true, 0)))
	// CLOCK_REALTIME stepped back (NTP): restart the window, publish nothing.
	p.Feed(base.Add(-30*time.Second), udpDatagram(tsPacket(256, true, 1)))
	if st.Snapshot().MDISeen {
		t.Error("backwards clock step must reset the window, not publish")
	}
}
