//go:build linux

// Package stream joins multicast groups and feeds datagrams to a tsparse.Parser.
package stream

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"

	"github.com/taihen/multiroom/internal/config"
	"github.com/taihen/multiroom/internal/tsparse"
)

const (
	rcvBufBytes = 8 << 20 // 8 MiB SO_RCVBUF request (capped by net.core.rmem_max)
	batchSize   = 64      // datagrams per recvmmsg
	readMTU     = 2048
	oobBytes    = 64 // room for one SO_RXQ_OVFL control message (uint32 + cmsghdr)
)

// Reader owns one stream's socket and parser.
type Reader struct {
	cfg   config.Stream
	stats *tsparse.Stats
	iface string
	log   *slog.Logger
	table time.Duration
}

// NewReader constructs a reader; Stats is exposed for the collector.
func NewReader(cfg config.Stream, iface string, table time.Duration, log *slog.Logger) *Reader {
	return &Reader{cfg: cfg, stats: &tsparse.Stats{}, iface: iface, log: log, table: table}
}

// Stats returns the live stats pointer.
func (r *Reader) Stats() *tsparse.Stats { return r.stats }

// Run joins the group and reads until ctx is cancelled. It self-heals: on any
// socket error it records a join error and retries with backoff.
func (r *Reader) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		if err := r.runOnce(ctx); err != nil {
			r.stats.JoinErrors.Add(1)
			r.log.Error("stream reader error", "name", r.cfg.Name, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
	}
}

func (r *Reader) runOnce(ctx context.Context) error {
	ifi, err := net.InterfaceByName(r.iface)
	if err != nil {
		return fmt.Errorf("interface %q: %w", r.iface, err)
	}
	var ovflErr error
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			// Allow two readers on the same group+port (e.g. an ASM and an SSM
			// view of one channel). Distinct groups no longer collide because we
			// bind the group address below, but identical group+port still need
			// SO_REUSEPORT to coexist.
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, rcvBufBytes)
			// SO_RXQ_OVFL backs kernel_rx_drops_total; if it fails to enable,
			// that metric silently stays 0, so capture the error and log it.
			ovflErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RXQ_OVFL, 1)
		})
	}}
	// Bind to the multicast group, NOT 0.0.0.0. An INADDR_ANY bind is filtered
	// by port only: with several streams sharing a port (the IPTV norm) every
	// socket would receive every co-port group's datagrams and conflate the
	// channels. Binding the group address makes the kernel deliver only this
	// group's datagrams here.
	bindAddr := net.JoinHostPort(r.cfg.Group, strconv.Itoa(r.cfg.Port))
	conn, err := lc.ListenPacket(ctx, "udp4", bindAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", bindAddr, err)
	}
	defer func() { _ = conn.Close() }()
	if ovflErr != nil {
		r.log.Error("SO_RXQ_OVFL enable failed; kernel_rx_drops_total will stay 0",
			"name", r.cfg.Name, "err", ovflErr)
	}

	pc := ipv4.NewPacketConn(conn)
	group := &net.UDPAddr{IP: net.ParseIP(r.cfg.Group)}
	if r.cfg.SourceIP != "" {
		src := &net.UDPAddr{IP: net.ParseIP(r.cfg.SourceIP)}
		if err := pc.JoinSourceSpecificGroup(ifi, group, src); err != nil {
			return fmt.Errorf("SSM join (%s,%s): %w", r.cfg.SourceIP, r.cfg.Group, err)
		}
	} else if err := pc.JoinGroup(ifi, group); err != nil {
		return fmt.Errorf("ASM join %s: %w", r.cfg.Group, err)
	}

	parser := tsparse.NewParser(r.stats, r.table)

	ms := make([]ipv4.Message, batchSize)
	for i := range ms {
		ms[i].Buffers = [][]byte{make([]byte, readMTU)}
		ms[i].OOB = make([]byte, oobBytes) // receive SO_RXQ_OVFL ancillary data
	}

	// Per-socket overflow accounting. SO_RXQ_OVFL reports a cumulative drop
	// count since the socket was opened; it resets to 0 when runOnce reopens
	// the socket on error. We track deltas against the last seen value so the
	// exported counter stays monotonic across reconnects.
	var lastDrops uint32
	var haveLast bool

	// Tick runs inline on this goroutine, never concurrently with Feed, so
	// Parser's non-atomic state needs no locking. The 1s read deadline below
	// guarantees we wake at least once per second to fire it, even while the
	// stream is silent (exactly when PAT/PMT timeouts and bitrate-to-zero
	// must still be reported).
	lastTick := time.Now()
	tick := func(now time.Time) {
		if now.Sub(lastTick) >= time.Second {
			parser.Tick(now)
			lastTick = now
		}
	}

	for ctx.Err() == nil {
		_ = pc.SetReadDeadline(time.Now().Add(time.Second))
		n, err := pc.ReadBatch(ms, 0)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				tick(time.Now()) // keep ticking while the stream is silent
				continue
			}
			return err
		}
		now := time.Now()
		for i := range n {
			parser.Feed(now, ms[i].Buffers[0][:ms[i].N])
			if ms[i].NN > 0 {
				if d, ok := parseRxqOvfl(ms[i].OOB[:ms[i].NN]); ok {
					if haveLast && d >= lastDrops {
						r.stats.KernelRxDrops.Add(uint64(d - lastDrops))
					}
					lastDrops, haveLast = d, true
				}
			}
		}
		tick(now)
	}
	return nil
}

// parseRxqOvfl extracts the cumulative SO_RXQ_OVFL drop count from a control-
// message blob. The kernel attaches it to the next datagram received after a
// receive-buffer overflow. Returns the count and whether it was present.
func parseRxqOvfl(oob []byte) (uint32, bool) {
	cmsgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return 0, false
	}
	for _, c := range cmsgs {
		if c.Header.Level == unix.SOL_SOCKET && c.Header.Type == unix.SO_RXQ_OVFL &&
			len(c.Data) >= 4 {
			return binary.NativeEndian.Uint32(c.Data), true
		}
	}
	return 0, false
}
