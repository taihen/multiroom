package collector

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"

	"github.com/taihen/multiroom/internal/tsparse"
)

func TestCollectorExposesMetrics(t *testing.T) {
	st := &tsparse.Stats{}
	st.TSPackets.Add(10)
	st.ContinuityErrors.Add(3)
	st.SetTransport(tsparse.TransportRTP)
	now := time.Unix(1_700_000_000, 0)
	st.SetLastPacketUnixNano(now.UnixNano())
	st.SetPATLastSeen(now.UnixNano())

	src := StaticSource{
		{Name: "bbc_one", Group: "239.1.1.1", Label: "BBC One", Stats: st},
	}
	c := New(src, 5*time.Second, func() time.Time { return now.Add(time.Second) })

	reg := prometheus.NewRegistry()
	reg.MustRegister(c)

	out, err := testutil.CollectAndFormat(c, expfmt.TypeTextPlain,
		"multiroom_ts_continuity_errors_total", "multiroom_stream_up",
		"multiroom_ts_pat_last_seen_timestamp_seconds")
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, `multiroom_ts_continuity_errors_total{channel="BBC One",name="bbc_one"} 3`) {
		t.Errorf("missing continuity errors series:\n%s", got)
	}
	if !strings.Contains(got, `multiroom_stream_up{channel="BBC One",name="bbc_one"} 1`) {
		t.Errorf("stream should be up (fresh packet):\n%s", got)
	}
	if !strings.Contains(got, `multiroom_ts_pat_last_seen_timestamp_seconds{channel="BBC One",name="bbc_one"} 1.7e+09`) {
		t.Errorf("missing PAT last-seen freshness gauge:\n%s", got)
	}
}

func TestCollectorOmitsUnseenPSIFreshness(t *testing.T) {
	st := &tsparse.Stats{}
	now := time.Unix(1_700_000_000, 0)
	st.SetLastPacketUnixNano(now.UnixNano()) // datagrams flowing, but no PAT yet
	src := StaticSource{{Name: "x", Group: "239.1.1.9", Stats: st}}
	c := New(src, 5*time.Second, func() time.Time { return now.Add(time.Second) })

	out, _ := testutil.CollectAndFormat(c, expfmt.TypeTextPlain,
		"multiroom_ts_pat_last_seen_timestamp_seconds")
	// Never-seen PSI must emit no series rather than a 1970 epoch that reads as
	// infinitely stale.
	if strings.Contains(string(out), "multiroom_ts_pat_last_seen_timestamp_seconds") {
		t.Errorf("unseen PAT must not emit a series:\n%s", out)
	}
}

func TestCollectorStaleIsDown(t *testing.T) {
	st := &tsparse.Stats{}
	old := time.Unix(1_700_000_000, 0)
	st.SetLastPacketUnixNano(old.UnixNano())
	src := StaticSource{{Name: "x", Group: "239.1.1.9", Stats: st}}
	c := New(src, 5*time.Second, func() time.Time { return old.Add(30 * time.Second) })

	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	out, _ := testutil.CollectAndFormat(c, expfmt.TypeTextPlain, "multiroom_stream_up")
	if !strings.Contains(string(out), `multiroom_stream_up{channel="",name="x"} 0`) {
		t.Errorf("stale stream should be down:\n%s", out)
	}
}

func TestCollectorExposesMDI(t *testing.T) {
	st := &tsparse.Stats{}
	st.LostTSPacketsEst.Add(7)
	st.SetMDI(10_000_000, 3000) // DF 10ms, MLR 3 pkts/s
	src := StaticSource{{Name: "x", Group: "239.1.1.9", Label: "X", Stats: st}}
	c := New(src, 5*time.Second, func() time.Time { return time.Unix(1_700_000_000, 0) })

	out, err := testutil.CollectAndFormat(c, expfmt.TypeTextPlain,
		"multiroom_mdi_df_seconds", "multiroom_mdi_mlr_packets_per_second",
		"multiroom_ts_continuity_lost_packets_estimate_total")
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, `multiroom_mdi_df_seconds{channel="X",name="x"} 0.01`) {
		t.Errorf("missing DF gauge:\n%s", got)
	}
	if !strings.Contains(got, `multiroom_mdi_mlr_packets_per_second{channel="X",name="x"} 3`) {
		t.Errorf("missing MLR gauge:\n%s", got)
	}
	if !strings.Contains(got, `multiroom_ts_continuity_lost_packets_estimate_total{channel="X",name="x"} 7`) {
		t.Errorf("missing lost-packet estimate counter:\n%s", got)
	}
}

func TestCollectorOmitsMDIUntilFirstWindow(t *testing.T) {
	st := &tsparse.Stats{}
	src := StaticSource{{Name: "x", Group: "239.1.1.9", Stats: st}}
	c := New(src, 5*time.Second, func() time.Time { return time.Unix(1_700_000_000, 0) })
	out, _ := testutil.CollectAndFormat(c, expfmt.TypeTextPlain,
		"multiroom_mdi_df_seconds", "multiroom_mdi_mlr_packets_per_second",
		"multiroom_ts_continuity_lost_packets_estimate_total")
	// No closed window yet: emitting DF=0/MLR=0 would read as a perfect stream
	// that was never actually measured (same rule as PSI freshness).
	if strings.Contains(string(out), "multiroom_mdi") {
		t.Errorf("MDI gauges must not exist before the first window:\n%s", out)
	}
	// The lost-packet counter is a plain counter, not window-gated: it must
	// exist at 0 from the start (counters may only ever start at 0).
	if !strings.Contains(string(out), `multiroom_ts_continuity_lost_packets_estimate_total{channel="",name="x"} 0`) {
		t.Errorf("lost-packet estimate counter must exist at 0 before the first window:\n%s", out)
	}
}
