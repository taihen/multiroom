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

	src := StaticSource{
		{Name: "bbc_one", Group: "239.1.1.1", Label: "BBC One", Stats: st},
	}
	c := New(src, 5*time.Second, func() time.Time { return now.Add(time.Second) })

	reg := prometheus.NewRegistry()
	reg.MustRegister(c)

	out, err := testutil.CollectAndFormat(c, expfmt.TypeTextPlain,
		"multiroom_ts_continuity_errors_total", "multiroom_stream_up")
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
