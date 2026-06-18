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

	up        *prometheus.Desc
	lastPkt   *prometheus.Desc
	bytes     *prometheus.Desc
	datagrams *prometheus.Desc
	bitrate   *prometheus.Desc
	tsPkts    *prometheus.Desc
	syncLoss  *prometheus.Desc
	ccErr     *prometheus.Desc
	patErr    *prometheus.Desc
	pmtErr    *prometheus.Desc
	crcErr    *prometheus.Desc
	scrambled *prometheus.Desc
	rxDrops   *prometheus.Desc
	joinErr   *prometheus.Desc
	rejoins   *prometheus.Desc
	rtpLost   *prometheus.Desc
	rtpReord  *prometheus.Desc
	rtpJitter *prometheus.Desc
	transport *prometheus.Desc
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
		up:        desc("stream_up", "1 if a datagram was seen within stale_timeout."),
		lastPkt:   desc("last_packet_timestamp_seconds", "Unix time of the last datagram."),
		bytes:     desc("received_bytes_total", "Total bytes received."),
		datagrams: desc("received_datagrams_total", "Total UDP datagrams received."),
		bitrate:   desc("bitrate_bps", "Bitrate over the last tick window, bits/sec."),
		tsPkts:    desc("ts_packets_total", "Total 188-byte TS packets parsed."),
		syncLoss:  desc("ts_sync_loss_total", "TS sync-byte alignment losses."),
		ccErr:     desc("ts_continuity_errors_total", "TS continuity-counter errors (all PIDs)."),
		patErr:    desc("ts_pat_errors_total", "PAT errors/timeouts (TR 101 290)."),
		pmtErr:    desc("ts_pmt_errors_total", "PMT errors/timeouts (TR 101 290)."),
		crcErr:    desc("ts_crc_errors_total", "PSI section CRC_32 failures (TR 101 290)."),
		scrambled: desc("ts_scrambled", "1 if scrambled TS packets were observed."),
		rxDrops:   desc("kernel_rx_drops_total", "Kernel UDP receive-buffer drops (SO_RXQ_OVFL)."),
		joinErr:   desc("stream_join_errors_total", "Multicast join failures."),
		rejoins:   desc("stream_rejoins_total", "Forced multicast re-joins after datagram silence (membership recovery)."),
		rtpLost:   desc("rtp_packets_lost_total", "RTP packets lost (sequence gaps)."),
		rtpReord:  desc("rtp_reorder_total", "RTP packets received out of order."),
		rtpJitter: desc("rtp_jitter_seconds", "RFC 3550 interarrival jitter, seconds."),
		transport: desc("transport_info", "Detected transport (value always 1).", "type"),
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
		g(c.bitrate, float64(snap.BitrateBPS))
		ct(c.tsPkts, snap.TSPackets)
		ct(c.syncLoss, snap.SyncLoss)
		ct(c.ccErr, snap.ContinuityErrors)
		ct(c.patErr, snap.PATErrors)
		ct(c.pmtErr, snap.PMTErrors)
		ct(c.crcErr, snap.CRCErrors)
		ct(c.rxDrops, snap.KernelRxDrops)
		ct(c.joinErr, snap.JoinErrors)
		ct(c.rejoins, snap.Rejoins)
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
