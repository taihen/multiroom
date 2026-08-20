package tsparse

import "time"

// MDI (RFC 4445) measurement. DF (Delay Factor) is the swing of a virtual
// buffer that fills with each arriving datagram's media bytes and drains at
// the window's own average media rate; MLR (Media Loss Rate) is lost media
// (TS) packets per second, derived from continuity-counter gap sizes so it
// works identically for RTP and plain UDP (a lost RTP datagram also opens CC
// gaps in the TS it carried; counting both would double-count).
//
// Windows are ~1s and close lazily: the first datagram arriving past the
// window end publishes it and starts the next. The reader's pump deliberately
// emits no time-based metrics, and MDI follows the same rule: during silence
// the gauges freeze at the last window (staleness is stream_up's job), and a
// window stretched past mdiMaxInterval is discarded because a DF/MLR computed
// over a mostly-silent span is a meaningless spike.
const (
	mdiInterval    = time.Second
	mdiMaxInterval = 2 * time.Second
	// maxMDIArrivals bounds window memory (~10x the datagram rate of a 20 Mbps
	// stream); hitting it sheds the window rather than growing without bound.
	maxMDIArrivals = 16384
)

// mdiArrival is one datagram's arrival, for the DF virtual-buffer simulation.
type mdiArrival struct {
	at    time.Time
	bytes int // complete TS packets only (RTP header and partial tail excluded)
}

// feedMDI records one recognized datagram into the current MDI window, first
// closing and publishing the previous window if now has passed its end. Feed
// calls this BEFORE walkTS, so the closing datagram's arrival and the CC gaps
// it reveals both land in the new window, with no cross-window smearing.
func (p *Parser) feedMDI(now time.Time, mediaBytes int) {
	switch {
	case p.mdiStart.IsZero():
		p.mdiStart = now
	case now.Before(p.mdiStart):
		// Clock stepped backwards (kernel timestamps are CLOCK_REALTIME, which
		// NTP can adjust): restart cleanly rather than publish a negative span.
		p.resetMDIWindow(now)
	case now.Sub(p.mdiStart) >= mdiInterval:
		if el := now.Sub(p.mdiStart); el <= mdiMaxInterval {
			p.publishMDI(el)
		}
		p.resetMDIWindow(now)
	case len(p.mdiArrivals) >= maxMDIArrivals:
		p.resetMDIWindow(now)
	}
	p.mdiArrivals = append(p.mdiArrivals, mdiArrival{at: now, bytes: mediaBytes})
}

// resetMDIWindow starts a fresh window at now, reusing the arrivals backing
// array so the steady state allocates nothing.
func (p *Parser) resetMDIWindow(now time.Time) {
	p.mdiStart = now
	p.mdiArrivals = p.mdiArrivals[:0]
	p.mdiLostTS = 0
}

// publishMDI computes DF and MLR for the closing window and stores them. The
// drain rate is the window's own average media rate, so no configured nominal
// bitrate is needed and a mux rate change does not bias the next window.
func (p *Parser) publishMDI(elapsed time.Duration) {
	sec := elapsed.Seconds()
	var total int
	for _, a := range p.mdiArrivals {
		total += a.bytes
	}
	if sec <= 0 || total == 0 {
		return
	}
	rate := float64(total) / sec
	df := computeDF(p.mdiArrivals, rate)
	mlr := float64(p.mdiLostTS) / sec
	p.stats.SetMDI(uint64(df*1e9), uint64(mlr*1e3))
}

// computeDF simulates the RFC 4445 virtual buffer: between arrivals it drains
// at rate bytes/s, at each arrival it fills by that datagram's media bytes.
// DF is the buffer's max-min swing divided by the rate, the seconds of
// buffering a receiver needs to absorb the stream's burstiness. The buffer may
// go negative (it is virtual); only the swing matters, so no clamping.
func computeDF(arrivals []mdiArrival, rate float64) float64 {
	vb, minVB, maxVB := 0.0, 0.0, 0.0
	prev := arrivals[0].at
	for i, a := range arrivals {
		if i > 0 {
			vb -= rate * a.at.Sub(prev).Seconds()
			prev = a.at
			if vb < minVB {
				minVB = vb
			}
		}
		vb += float64(a.bytes)
		if vb > maxVB {
			maxVB = vb
		}
	}
	return (maxVB - minVB) / rate
}
