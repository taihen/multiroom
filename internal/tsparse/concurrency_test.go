package tsparse

import (
	"sync"
	"testing"
	"time"
)

// TestParserFeedSnapshotNoRace mirrors the real wiring: one goroutine drives
// Feed (the sole writer of all parser state) while another reads via
// Stats.Snapshot, exactly as the collector scrapes concurrently. The parser's
// maps are touched only by Feed; the collector sees them only through the atomic
// Stats fields. This must run clean under `go test -race`.
func TestParserFeedSnapshotNoRace(t *testing.T) {
	st := &Stats{}
	p := NewParser(st)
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
		for range iters {
			_ = st.Snapshot()
		}
	}()

	wg.Wait()

	// Sanity: the feeder goroutine actually parsed packets (guards against the
	// test silently passing on a no-op parser).
	if got := st.Snapshot().TSPackets; got == 0 {
		t.Fatalf("TSPackets = 0, want > 0; parser did no work")
	}
}
