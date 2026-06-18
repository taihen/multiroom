package tsparse

import "sync/atomic"

// Stats holds all exported counters for one stream. Every field is written
// only by the owning reader goroutine (via Parser) and read concurrently by
// the collector via Snapshot, so all access is atomic.
type Stats struct {
	Datagrams        atomic.Uint64
	Bytes            atomic.Uint64
	TSPackets        atomic.Uint64
	SyncLoss         atomic.Uint64
	ContinuityErrors atomic.Uint64
	PATErrors        atomic.Uint64
	PMTErrors        atomic.Uint64
	CRCErrors        atomic.Uint64
	JoinErrors       atomic.Uint64
	Rejoins          atomic.Uint64
	KernelRxDrops    atomic.Uint64
	RTPLost          atomic.Uint64
	RTPReorder       atomic.Uint64

	scrambled          atomic.Bool
	transport          atomic.Int32
	lastPacketUnixNano atomic.Int64
	bitrateBPS         atomic.Uint64
	rtpJitterNanos     atomic.Uint64 // jitter expressed in nanoseconds
}

// SetScrambled records whether scrambled packets were seen.
func (s *Stats) SetScrambled(v bool) { s.scrambled.Store(v) }

// SetTransport records the detected transport.
func (s *Stats) SetTransport(t Transport) { s.transport.Store(int32(t)) }

// SetLastPacketUnixNano records the arrival time of the last datagram.
func (s *Stats) SetLastPacketUnixNano(n int64) { s.lastPacketUnixNano.Store(n) }

// SetBitrateBPS records the most recent bitrate sample.
func (s *Stats) SetBitrateBPS(v uint64) { s.bitrateBPS.Store(v) }

// SetRTPJitterNanos records the most recent RFC 3550 jitter sample (ns).
func (s *Stats) SetRTPJitterNanos(v uint64) { s.rtpJitterNanos.Store(v) }

// Snapshot is a consistent-enough point-in-time copy for one scrape.
type Snapshot struct {
	Datagrams          uint64
	Bytes              uint64
	TSPackets          uint64
	SyncLoss           uint64
	ContinuityErrors   uint64
	PATErrors          uint64
	PMTErrors          uint64
	CRCErrors          uint64
	JoinErrors         uint64
	Rejoins            uint64
	KernelRxDrops      uint64
	RTPLost            uint64
	RTPReorder         uint64
	Scrambled          bool
	Transport          Transport
	LastPacketUnixNano int64
	BitrateBPS         uint64
	RTPJitterNanos     uint64
}

// Snapshot reads all fields atomically.
func (s *Stats) Snapshot() Snapshot {
	return Snapshot{
		Datagrams:          s.Datagrams.Load(),
		Bytes:              s.Bytes.Load(),
		TSPackets:          s.TSPackets.Load(),
		SyncLoss:           s.SyncLoss.Load(),
		ContinuityErrors:   s.ContinuityErrors.Load(),
		PATErrors:          s.PATErrors.Load(),
		PMTErrors:          s.PMTErrors.Load(),
		CRCErrors:          s.CRCErrors.Load(),
		JoinErrors:         s.JoinErrors.Load(),
		Rejoins:            s.Rejoins.Load(),
		KernelRxDrops:      s.KernelRxDrops.Load(),
		RTPLost:            s.RTPLost.Load(),
		RTPReorder:         s.RTPReorder.Load(),
		Scrambled:          s.scrambled.Load(),
		Transport:          Transport(s.transport.Load()),
		LastPacketUnixNano: s.lastPacketUnixNano.Load(),
		BitrateBPS:         s.bitrateBPS.Load(),
		RTPJitterNanos:     s.rtpJitterNanos.Load(),
	}
}
