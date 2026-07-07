package tsparse

import "sync/atomic"

// Stats holds all exported counters for one stream. Every field is written
// only by the owning reader goroutine (via Parser) and read concurrently by
// the collector via Snapshot, so all access is atomic.
type Stats struct {
	Datagrams atomic.Uint64
	Bytes     atomic.Uint64
	TSPackets atomic.Uint64
	SyncLoss  atomic.Uint64
	// UndetectedDatagrams counts datagrams whose framing was recognized as
	// neither raw UDP/TS nor RTP/TS. It is kept distinct from SyncLoss (which is
	// TS_sync_loss WITHIN a recognized datagram) so framing health is observable
	// directly: undetected==0 proves every datagram was UDP/TS or RTP/TS, rather
	// than that fact being inferred from SyncLoss happening to be 0.
	UndetectedDatagrams atomic.Uint64
	ContinuityErrors    atomic.Uint64
	// TransportErrors counts TS packets with the transport_error_indicator set
	// (TR 101 290 P1 1.2): an upstream demod/IRD flagged uncorrectable errors
	// before the datagram reached this probe, so it distinguishes a degraded
	// source feed from loss on the local multicast path.
	TransportErrors atomic.Uint64
	// NullPackets counts null-PID (0x1FFF) stuffing packets. A rising null ratio
	// means the encoder shed real bitrate (a quality drop) without losing
	// packets, which continuity/CRC errors do not reveal.
	NullPackets atomic.Uint64
	// Discontinuities counts adaptation-field discontinuity_indicator occurrences
	// (encoder splice/restart, PCR reset). These legitimately suppress a
	// continuity error, so counting them keeps that event visible.
	Discontinuities atomic.Uint64
	// PCRErrors counts PCR_repetition violations (TR 101 290 P2): successive PCRs
	// on the PCR_PID more than 100 ms apart, which breaks decoder clock recovery.
	PCRErrors     atomic.Uint64
	CRCErrors     atomic.Uint64
	JoinErrors    atomic.Uint64
	Rejoins       atomic.Uint64
	KernelRxDrops atomic.Uint64
	RTPLost       atomic.Uint64
	RTPReorder    atomic.Uint64
	// LostTSPacketsEst estimates TS packets lost, from continuity-counter gap
	// sizes ((cc - expected) mod 16 per gap event). ContinuityErrors counts gap
	// EVENTS; this counts missing PACKETS — the quantity MDI MLR and provider
	// loss graphs measure. A burst of more than 15 lost packets on one PID
	// undercounts (mod-16 wrap).
	LostTSPacketsEst atomic.Uint64

	scrambled          atomic.Bool
	transport          atomic.Int32
	lastPacketUnixNano atomic.Int64
	rtpJitterNanos     atomic.Uint64 // RFC 3550 media-clock jitter (RTP only), ns
	arrivalJitterNanos atomic.Uint64 // EWMA inter-arrival jitter, all transports, ns
	pcrJitterNanos     atomic.Uint64 // EWMA PCR-clock vs arrival-clock drift (TR 101 290 P2), ns
	// MDI (RFC 4445), published once per closed ~1s window by Parser.publishMDI.
	// Gauges hold the LAST closed window and freeze during silence (staleness is
	// stream_up's job). mdiSeen gates emission so a stream that has not yet
	// closed a window emits no series rather than a fake-perfect DF=0/MLR=0.
	mdiDFNanos  atomic.Uint64 // Delay Factor, nanoseconds
	mdiMLRMilli atomic.Uint64 // Media Loss Rate, milli-packets per second
	mdiSeen     atomic.Bool

	// PSI freshness, exposed as raw timestamps. The exporter no longer derives
	// PAT/PMT *timeouts* itself (that was a fixed-cadence background counter):
	// it publishes when each table was last seen valid and lets PromQL decide
	// staleness, so the timeout threshold lives in alert rules, not the binary.
	// 0 means "never seen". patLastSeen is the last CRC-valid PAT; pmtLastSeen
	// is the OLDEST tracked PMT (the value a timeout check cares about).
	patLastSeenUnixNano atomic.Int64
	pmtLastSeenUnixNano atomic.Int64
	// Component (elementary-stream) liveness, TR 101 290 P1 PID_error. The PMT can
	// stay fresh while a video/audio PID stops (black/silent screen), so this
	// publishes the OLDEST tracked component's last-seen time (0 = none tracked)
	// plus how many components are tracked, letting PromQL decide staleness and
	// flag a component vanishing from the PMT.
	componentLastSeenUnixNano atomic.Int64
	componentsTracked         atomic.Int64
}

// SetScrambled records whether scrambled packets were seen.
func (s *Stats) SetScrambled(v bool) { s.scrambled.Store(v) }

// SetTransport records the detected transport.
func (s *Stats) SetTransport(t Transport) { s.transport.Store(int32(t)) }

// SetLastPacketUnixNano records the arrival time of the last datagram.
func (s *Stats) SetLastPacketUnixNano(n int64) { s.lastPacketUnixNano.Store(n) }

// SetRTPJitterNanos records the most recent RFC 3550 jitter sample (ns).
func (s *Stats) SetRTPJitterNanos(v uint64) { s.rtpJitterNanos.Store(v) }

// SetArrivalJitterNanos records the most recent inter-arrival jitter EWMA (ns).
func (s *Stats) SetArrivalJitterNanos(v uint64) { s.arrivalJitterNanos.Store(v) }

// SetPCRJitterNanos records the most recent PCR-vs-arrival jitter EWMA (ns).
func (s *Stats) SetPCRJitterNanos(v uint64) { s.pcrJitterNanos.Store(v) }

// SetMDI publishes one closed MDI window's Delay Factor (ns) and Media Loss
// Rate (milli-packets/s) and marks MDI as measured so the collector emits it.
func (s *Stats) SetMDI(dfNanos, mlrMilli uint64) {
	s.mdiDFNanos.Store(dfNanos)
	s.mdiMLRMilli.Store(mlrMilli)
	s.mdiSeen.Store(true)
}

// SetPATLastSeen records when a CRC-valid PAT was last observed (Unix nanos).
func (s *Stats) SetPATLastSeen(n int64) { s.patLastSeenUnixNano.Store(n) }

// SetPMTLastSeen records the oldest tracked PMT's last-seen time (Unix nanos),
// i.e. the freshness of the least-recently-refreshed program map. 0 clears it.
func (s *Stats) SetPMTLastSeen(n int64) { s.pmtLastSeenUnixNano.Store(n) }

// SetComponentLastSeen records the oldest tracked elementary stream's last-seen
// time (Unix nanos), the freshness of the least-recently-seen component. 0 means
// no component is tracked.
func (s *Stats) SetComponentLastSeen(n int64) { s.componentLastSeenUnixNano.Store(n) }

// SetComponentsTracked records how many elementary PIDs the latest PMT(s) advertise.
func (s *Stats) SetComponentsTracked(n int64) { s.componentsTracked.Store(n) }

// Snapshot is a consistent-enough point-in-time copy for one scrape.
type Snapshot struct {
	Datagrams                 uint64
	Bytes                     uint64
	TSPackets                 uint64
	SyncLoss                  uint64
	UndetectedDatagrams       uint64
	ContinuityErrors          uint64
	TransportErrors           uint64
	NullPackets               uint64
	Discontinuities           uint64
	PCRErrors                 uint64
	CRCErrors                 uint64
	JoinErrors                uint64
	Rejoins                   uint64
	KernelRxDrops             uint64
	RTPLost                   uint64
	RTPReorder                uint64
	LostTSPacketsEst          uint64
	Scrambled                 bool
	Transport                 Transport
	LastPacketUnixNano        int64
	RTPJitterNanos            uint64
	ArrivalJitterNanos        uint64
	PCRJitterNanos            uint64
	MDIDFNanos                uint64
	MDIMLRMilli               uint64
	MDISeen                   bool
	PATLastSeenUnixNano       int64
	PMTLastSeenUnixNano       int64
	ComponentLastSeenUnixNano int64
	ComponentsTracked         int64
}

// Snapshot reads all fields atomically.
func (s *Stats) Snapshot() Snapshot {
	return Snapshot{
		Datagrams:                 s.Datagrams.Load(),
		Bytes:                     s.Bytes.Load(),
		TSPackets:                 s.TSPackets.Load(),
		SyncLoss:                  s.SyncLoss.Load(),
		UndetectedDatagrams:       s.UndetectedDatagrams.Load(),
		ContinuityErrors:          s.ContinuityErrors.Load(),
		TransportErrors:           s.TransportErrors.Load(),
		NullPackets:               s.NullPackets.Load(),
		Discontinuities:           s.Discontinuities.Load(),
		PCRErrors:                 s.PCRErrors.Load(),
		CRCErrors:                 s.CRCErrors.Load(),
		JoinErrors:                s.JoinErrors.Load(),
		Rejoins:                   s.Rejoins.Load(),
		KernelRxDrops:             s.KernelRxDrops.Load(),
		RTPLost:                   s.RTPLost.Load(),
		RTPReorder:                s.RTPReorder.Load(),
		LostTSPacketsEst:          s.LostTSPacketsEst.Load(),
		Scrambled:                 s.scrambled.Load(),
		Transport:                 Transport(s.transport.Load()),
		LastPacketUnixNano:        s.lastPacketUnixNano.Load(),
		RTPJitterNanos:            s.rtpJitterNanos.Load(),
		ArrivalJitterNanos:        s.arrivalJitterNanos.Load(),
		PCRJitterNanos:            s.pcrJitterNanos.Load(),
		MDIDFNanos:                s.mdiDFNanos.Load(),
		MDIMLRMilli:               s.mdiMLRMilli.Load(),
		MDISeen:                   s.mdiSeen.Load(),
		PATLastSeenUnixNano:       s.patLastSeenUnixNano.Load(),
		PMTLastSeenUnixNano:       s.pmtLastSeenUnixNano.Load(),
		ComponentLastSeenUnixNano: s.componentLastSeenUnixNano.Load(),
		ComponentsTracked:         s.componentsTracked.Load(),
	}
}
