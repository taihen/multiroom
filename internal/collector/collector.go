// Package collector adapts per-stream tsparse.Stats into Prometheus metrics.
package collector

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/taihen/multiroom/internal/tsparse"
)

// StreamSource names a stream and points at its live Stats.
type StreamSource struct {
	Name  string
	Group string
	Label string
	Stats *tsparse.Stats
}

// StaticSource is a fixed slice of streams implementing Source.
type StaticSource []StreamSource

// Source yields the current set of streams at scrape time (supports reload).
type Source interface{ Streams() []StreamSource }

// Streams returns the fixed slice of streams.
func (s StaticSource) Streams() []StreamSource { return s }

// Collector implements prometheus.Collector.
type Collector struct {
	src          Source
	staleTimeout time.Duration
	now          func() time.Time

	up           *prometheus.Desc
	lastPkt      *prometheus.Desc
	bytes        *prometheus.Desc
	datagrams    *prometheus.Desc
	tsPkts       *prometheus.Desc
	syncLoss     *prometheus.Desc
	undetected   *prometheus.Desc
	ccErr        *prometheus.Desc
	lostEst      *prometheus.Desc
	teiErr       *prometheus.Desc
	nullPkts     *prometheus.Desc
	discont      *prometheus.Desc
	pcrErr       *prometheus.Desc
	patLastSeen  *prometheus.Desc
	pmtLastSeen  *prometheus.Desc
	compLastSeen *prometheus.Desc
	compTracked  *prometheus.Desc
	crcErr       *prometheus.Desc
	scrambled    *prometheus.Desc
	rxDrops      *prometheus.Desc
	joinErr      *prometheus.Desc
	rejoins      *prometheus.Desc
	rtpLost      *prometheus.Desc
	rtpReord     *prometheus.Desc
	rtpJitter    *prometheus.Desc
	arrJitter    *prometheus.Desc
	pcrJitter    *prometheus.Desc
	mdiDF        *prometheus.Desc
	mdiMLR       *prometheus.Desc
	transport    *prometheus.Desc
}

var labels = []string{"name", "channel"}

func desc(name, help string, extra ...string) *prometheus.Desc {
	return prometheus.NewDesc("multiroom_"+name, help, append(append([]string{}, labels...), extra...), nil)
}

// New builds a collector. nowFn is injectable for tests.
func New(src Source, staleTimeout time.Duration, nowFn func() time.Time) *Collector {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Collector{
		src: src, staleTimeout: staleTimeout, now: nowFn,
		up:           desc("stream_up", "1 if a datagram was seen within stale_timeout."),
		lastPkt:      desc("last_packet_timestamp_seconds", "Unix time of the last datagram."),
		bytes:        desc("received_bytes_total", "Total bytes received."),
		datagrams:    desc("received_datagrams_total", "Total UDP datagrams received."),
		tsPkts:       desc("ts_packets_total", "Total 188-byte TS packets parsed."),
		syncLoss:     desc("ts_sync_loss_total", "TS sync-byte alignment losses within a recognized datagram."),
		undetected:   desc("undetected_datagrams_total", "Datagrams whose framing was neither UDP/TS nor RTP/TS; 0 means every datagram's transport was recognized."),
		ccErr:        desc("ts_continuity_errors_total", "TS continuity-counter errors (all PIDs)."),
		lostEst:      desc("ts_continuity_lost_packets_estimate_total", "Estimated TS packets lost, from continuity-counter gap sizes; ts_continuity_errors_total counts gap events, this counts packets (bursts >15 per PID undercount, mod-16)."),
		teiErr:       desc("ts_transport_errors_total", "TS packets with transport_error_indicator set; an upstream demod flagged uncorrectable errors (TR 101 290 P1)."),
		nullPkts:     desc("ts_null_packets_total", "Null-PID (0x1FFF) stuffing packets; a rising ratio to ts_packets_total signals an encoder bitrate drop."),
		discont:      desc("ts_discontinuities_total", "Adaptation-field discontinuity_indicator occurrences (encoder splice/restart, PCR reset)."),
		pcrErr:       desc("pcr_errors_total", "PCR_repetition errors: successive PCRs more than 100ms apart, breaking decoder clock recovery (TR 101 290 P2)."),
		patLastSeen:  desc("ts_pat_last_seen_timestamp_seconds", "Unix time a CRC-valid PAT was last seen; alert on time()-this (TR 101 290)."),
		pmtLastSeen:  desc("ts_pmt_last_seen_timestamp_seconds", "Unix time the oldest tracked PMT was last seen; alert on time()-this (TR 101 290)."),
		compLastSeen: desc("ts_component_oldest_last_seen_timestamp_seconds", "Unix time the oldest advertised elementary stream (video/audio/data PID) was last seen; alert on time()-this for PID_error / black-screen (TR 101 290 P1)."),
		compTracked:  desc("ts_components_tracked", "Number of elementary PIDs the current PMT(s) advertise; a drop signals a component removed from the PMT."),
		crcErr:       desc("ts_crc_errors_total", "PSI section CRC_32 failures (TR 101 290)."),
		scrambled:    desc("ts_scrambled", "1 if scrambled TS packets were observed."),
		rxDrops:      desc("kernel_rx_drops_total", "Kernel UDP receive-buffer drops (SO_RXQ_OVFL)."),
		joinErr:      desc("stream_join_errors_total", "Multicast join failures."),
		rejoins:      desc("stream_rejoins_total", "Forced multicast re-joins after datagram silence (membership recovery)."),
		rtpLost:      desc("rtp_packets_lost_total", "RTP packets lost (sequence gaps)."),
		rtpReord:     desc("rtp_reorder_total", "RTP packets received out of order."),
		rtpJitter:    desc("rtp_jitter_seconds", "RFC 3550 media-clock interarrival jitter, seconds (RTP only)."),
		arrJitter:    desc("arrival_jitter_seconds", "EWMA inter-arrival jitter from kernel receive timestamps, seconds (all transports, incl. plain UDP)."),
		pcrJitter:    desc("pcr_jitter_seconds", "EWMA drift between the PCR (27MHz encoder clock) and kernel arrival times, seconds (TR 101 290 P2)."),
		mdiDF:        desc("mdi_df_seconds", "MDI Delay Factor (RFC 4445) over the last ~1s window: virtual-buffer swing at the window's own media rate. Multiply by 1e3 to compare with provider DF milliseconds."),
		mdiMLR:       desc("mdi_mlr_packets_per_second", "MDI Media Loss Rate (RFC 4445) over the last ~1s window: CC-derived lost TS packets per second."),
		transport:    desc("transport_info", "Detected transport (value always 1).", "type"),
	}
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, ch)
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	now := c.now()
	for _, s := range c.src.Streams() {
		snap := s.Stats.Snapshot()
		lv := []string{s.Name, s.Label}

		g := func(d *prometheus.Desc, v float64) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, lv...)
		}
		ct := func(d *prometheus.Desc, v uint64) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), lv...)
		}

		up := 0.0
		if snap.LastPacketUnixNano != 0 &&
			now.Sub(time.Unix(0, snap.LastPacketUnixNano)) <= c.staleTimeout {
			up = 1
		}
		g(c.up, up)
		if snap.LastPacketUnixNano != 0 {
			g(c.lastPkt, float64(snap.LastPacketUnixNano)/1e9)
		}
		ct(c.bytes, snap.Bytes)
		ct(c.datagrams, snap.Datagrams)
		ct(c.tsPkts, snap.TSPackets)
		ct(c.syncLoss, snap.SyncLoss)
		ct(c.undetected, snap.UndetectedDatagrams)
		ct(c.ccErr, snap.ContinuityErrors)
		ct(c.lostEst, snap.LostTSPacketsEst)
		ct(c.teiErr, snap.TransportErrors)
		ct(c.nullPkts, snap.NullPackets)
		ct(c.discont, snap.Discontinuities)
		ct(c.pcrErr, snap.PCRErrors)
		// Arrival jitter is derived from kernel receive timestamps and so exists
		// for every transport, unlike rtp_jitter_seconds (media-clock, RTP only).
		g(c.arrJitter, float64(snap.ArrivalJitterNanos)/1e9)
		// PCR jitter is the encoder-clock vs arrival-clock drift; 0 when the stream
		// carries no PCR (so it never false-trips a threshold alert).
		g(c.pcrJitter, float64(snap.PCRJitterNanos)/1e9)
		// Freshness timestamps: emit only once seen (0 => never), so a stream that
		// has not yet produced a PAT/PMT has no series rather than a 1970 epoch
		// that would read as infinitely stale.
		if snap.PATLastSeenUnixNano != 0 {
			g(c.patLastSeen, float64(snap.PATLastSeenUnixNano)/1e9)
		}
		if snap.PMTLastSeenUnixNano != 0 {
			g(c.pmtLastSeen, float64(snap.PMTLastSeenUnixNano)/1e9)
		}
		// Component liveness: emit only once a PMT has advertised elementary PIDs
		// (0 => none tracked), so a stream not yet parsed has no series rather than
		// a 1970 epoch that reads as infinitely stale.
		if snap.ComponentLastSeenUnixNano != 0 {
			g(c.compLastSeen, float64(snap.ComponentLastSeenUnixNano)/1e9)
			g(c.compTracked, float64(snap.ComponentsTracked))
		}
		ct(c.crcErr, snap.CRCErrors)
		ct(c.rxDrops, snap.KernelRxDrops)
		ct(c.joinErr, snap.JoinErrors)
		ct(c.rejoins, snap.Rejoins)
		// MDI gauges exist only once a window has closed: DF=0/MLR=0 on a
		// never-measured stream would read as perfect rather than unknown.
		if snap.MDISeen {
			g(c.mdiDF, float64(snap.MDIDFNanos)/1e9)
			g(c.mdiMLR, float64(snap.MDIMLRMilli)/1e3)
		}
		scr := 0.0
		if snap.Scrambled {
			scr = 1
		}
		g(c.scrambled, scr)

		if snap.Transport == tsparse.TransportRTP {
			ct(c.rtpLost, snap.RTPLost)
			ct(c.rtpReord, snap.RTPReorder)
			g(c.rtpJitter, float64(snap.RTPJitterNanos)/1e9)
		}
		ch <- prometheus.MustNewConstMetric(c.transport, prometheus.GaugeValue, 1,
			append(append([]string{}, lv...), snap.Transport.String())...)
	}
}
