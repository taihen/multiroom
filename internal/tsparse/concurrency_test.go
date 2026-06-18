package tsparse

import (
	"sync"
	"testing"
	"time"
)

// TestParserFeedTickNoRace exercises Feed and Tick from two goroutines, which
// is how the real reader wiring drives a Parser. Both methods touch the
// non-atomic lastPMT map and lastPAT/patSeen fields, so this must run clean
// under `go test -race`. Run with -race to make a regression visible.
func TestParserFeedTickNoRace(t *testing.T) {
	st := &Stats{}
	p := NewParser(st, time.Second)
	now := time.Unix(1_700_000_000, 0)
	pat := udpDatagram(patPacket(0x0100))
	pmt := udpDatagram(pmtPacket(0x0100))

	const iters = 50_000
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := range iters {
			ts := now.Add(time.Duration(i) * time.Millisecond)
			p.Feed(ts, pat)
			p.Feed(ts, pmt)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range iters {
			p.Tick(now.Add(time.Duration(i) * time.Millisecond))
		}
	}()

	wg.Wait()

	// Sanity: the feeder goroutine actually parsed packets (guards against the
	// test silently passing on a no-op parser).
	if got := st.Snapshot().TSPackets; got == 0 {
		t.Fatalf("TSPackets = 0, want > 0; parser did no work")
	}
}
