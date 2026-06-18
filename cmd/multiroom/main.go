// Command multiroom is a Prometheus exporter for IPTV multicast streams.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/taihen/multiroom/internal/collector"
	"github.com/taihen/multiroom/internal/config"
	"github.com/taihen/multiroom/internal/stream"
)

// version is set via -ldflags at build time.
var version = "dev"

func main() {
	cfgPath := flag.String("config", "/etc/multiroom/config.yaml", "path to config file")
	logLevel := flag.String("log.level", "info", "log level: debug|info|warn|error")
	flag.Parse()

	log := newLogger(*logLevel)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("config load failed", "err", err) // fail fast on syntax/validation
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sup := newSupervisor(cfg.Interface, cfg.TableTimeout, cfg.RejoinAfter, log)
	sup.apply(ctx, cfg.Streams)
	go sup.runTicker(ctx)

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	reg.MustRegister(buildInfo())
	reg.MustRegister(streamCount(sup))
	reg.MustRegister(collector.New(sup, cfg.StaleTimeout, time.Now))

	startConfigWatch(ctx, *cfgPath, log, func(c *config.Config) { sup.apply(ctx, c.Streams) })

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/-/healthy", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("/-/ready", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html><head><title>multiroom</title></head><body><h1>multiroom</h1><a href="/metrics">metrics</a></body></html>`))
	})

	srv := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Info("listening", "addr", cfg.Listen, "version", version)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("http server failed", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	sup.stopAll()
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(level))
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func buildInfo() prometheus.Collector {
	g := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "multiroom_build_info", Help: "Build info (value always 1).",
	}, []string{"version"})
	g.WithLabelValues(version).Set(1)
	return g
}

// streamCount exposes how many streams are currently configured.
func streamCount(sup *supervisor) prometheus.Collector {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "multiroom_config_streams",
		Help: "Number of streams currently configured.",
	}, func() float64 { return float64(len(sup.Streams())) })
}

// supervisor manages one Reader goroutine per stream and implements collector.Source.
type supervisor struct {
	iface  string
	table  time.Duration
	rejoin time.Duration
	log    *slog.Logger

	mu      sync.RWMutex
	readers map[string]*managedReader
}

type managedReader struct {
	src    collector.StreamSource
	reader *stream.Reader // long-lived parser is ticked centrally (see runTicker)
	spec   config.Stream  // last-applied spec, used to detect in-place changes
	cancel context.CancelFunc
}

func newSupervisor(iface string, table, rejoin time.Duration, log *slog.Logger) *supervisor {
	return &supervisor{iface: iface, table: table, rejoin: rejoin, log: log, readers: map[string]*managedReader{}}
}

// Streams implements collector.Source.
func (s *supervisor) Streams() []collector.StreamSource {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]collector.StreamSource, 0, len(s.readers))
	for _, mr := range s.readers {
		out = append(out, mr.src)
	}
	return out
}

// apply reconciles running readers to the desired stream set (reload-safe):
// start new, stop removed, leave unchanged ones (and their counters) alone.
func (s *supervisor) apply(ctx context.Context, streams []config.Stream) {
	desired := map[string]config.Stream{}
	for _, st := range streams {
		desired[st.Name] = st
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for name, mr := range s.readers {
		if _, ok := desired[name]; !ok {
			mr.cancel()
			delete(s.readers, name)
			s.log.Info("stopped stream", "name", name)
		}
	}
	for name, st := range desired {
		if mr, ok := s.readers[name]; ok {
			if mr.spec == st {
				continue // unchanged: leave the reader and its counters alone
			}
			// group/port/source_ip changed: the old socket is bound to the old
			// group, so restart on the new spec rather than silently ignoring it.
			mr.cancel()
			delete(s.readers, name)
			s.log.Info("restarting stream on config change", "name", name)
		}
		rctx, cancel := context.WithCancel(ctx)
		rd := stream.NewReader(st, s.iface, s.table, s.rejoin, s.log)
		go rd.Run(rctx)
		s.readers[name] = &managedReader{
			src:    collector.StreamSource{Name: st.Name, Group: st.Group, Label: st.ChannelLabel, Stats: rd.Stats()},
			reader: rd,
			spec:   st,
			cancel: cancel,
		}
		s.log.Info("started stream", "name", name, "group", st.Group)
	}
}

// runTicker drives every reader's parser on a single ~1s cadence, independent
// of each reader's socket I/O. This guarantees time-derived metrics (bitrate,
// PAT/PMT timeouts) keep advancing while a reader is blocked in recvmmsg or
// sitting in its reconnect backoff — i.e. exactly during an outage. With the
// socket down the byte counter stops growing, so Tick computes a zero delta and
// bitrate_bps decays to 0 instead of freezing at its last value.
func (s *supervisor) runTicker(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.mu.RLock()
			for _, mr := range s.readers {
				mr.reader.Parser().Tick(now)
			}
			s.mu.RUnlock()
		}
	}
}

func (s *supervisor) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, mr := range s.readers {
		mr.cancel()
		delete(s.readers, name)
	}
}

func startConfigWatch(ctx context.Context, path string, log *slog.Logger, onChange func(*config.Config)) {
	reload := func(reason string) {
		cfg, err := config.Load(path)
		if err != nil {
			log.Error("config reload failed; keeping previous config", "reason", reason, "err", err)
			return
		}
		onChange(cfg)
		log.Info("config reloaded", "reason", reason, "streams", len(cfg.Streams))
	}

	// SIGHUP
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				reload("SIGHUP")
			}
		}
	}()

	// fsnotify on the file's directory (editors replace inodes on save)
	w, err := fsnotify.NewWatcher()
	if err != nil {
		log.Error("fsnotify init failed; SIGHUP reload still available", "err", err)
		return
	}
	dir := filepath.Dir(path)
	if err := w.Add(dir); err != nil {
		log.Error("fsnotify watch failed", "dir", dir, "err", err)
		_ = w.Close()
		return
	}
	go func() {
		defer func() { _ = w.Close() }()
		var debounce <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-w.Events:
				if filepath.Clean(ev.Name) == filepath.Clean(path) {
					debounce = time.After(200 * time.Millisecond) // coalesce rapid writes
				}
			case <-debounce:
				reload("file change")
				debounce = nil
			case err := <-w.Errors:
				log.Error("fsnotify error", "err", err)
			}
		}
	}()
}
