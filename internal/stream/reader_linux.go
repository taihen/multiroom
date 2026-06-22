//go:build linux

package stream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

// Run joins the group and reads until ctx is cancelled. It self-heals: on any
// socket error it records a join error and retries with backoff.
func (r *Reader) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := r.runOnce(ctx)
		switch {
		case err == nil:
			backoff = time.Second
		case errors.Is(err, errSilentRejoin):
			// Deliberate recovery after silence, not a fault: count it
			// separately and re-dial immediately so the kernel re-issues the
			// IGMP join. Distinguishes a flapping membership (rejoins climb,
			// then up recovers) from a dead source (rejoins climb, up stays 0).
			r.stats.Rejoins.Add(1)
			r.log.Info("re-joining multicast group after silence",
				"name", r.cfg.Name, "group", r.cfg.Group)
			backoff = time.Second
		default:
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
		}
	}
}

// runOnce dials one socket and pumps it until error or cancellation. A panic in
// the read/parse path is converted to an error so one stream's failure restarts
// only that reader, instead of crashing the process and taking every other
// stream on the probe down with it.
func (r *Reader) runOnce(ctx context.Context) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("reader panic: %v", v)
		}
	}()
	src, err := r.dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	// Fresh socket => fresh CC/RTP baseline, but keep the PSI freshness
	// timestamps alive so a stale stream keeps reading as stale across the
	// reconnect instead of resetting to "just seen".
	r.parser.ResetLink()
	return r.pump(ctx, src)
}

// dial performs all OS-touching setup and returns a ready packetSource.
func (r *Reader) dial(ctx context.Context) (packetSource, error) {
	ifi, err := net.InterfaceByName(r.iface)
	if err != nil {
		return nil, fmt.Errorf("interface %q: %w", r.iface, err)
	}
	var ovflErr, tsErr error
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			// SO_REUSEADDR (NOT SO_REUSEPORT) lets several streams share a UDP port
			// — the IPTV norm — and lets two readers watch the same group+port (an
			// ASM and an SSM view). SO_REUSEPORT must NOT be used here: it hashes
			// each datagram to ONE socket in the same-port group by 4-tuple,
			// independent of multicast membership, so a channel's flow lands on a
			// socket that joined a different group and (with IP_MULTICAST_ALL=0) is
			// dropped — starving that reader and flapping as rejoin churn reshuffles
			// the hash. SO_REUSEADDR has no such load-balancing: every joined socket
			// receives its group's datagrams.
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			// IP_MULTICAST_ALL defaults to 1, which delivers to a wildcard-bound
			// socket EVERY group joined anywhere in the process, not just the group
			// this socket joined (a udp4 multicast ListenPacket binds to 0.0.0.0:port
			// regardless of the address passed). With several streams sharing a port
			// that cross-delivers every channel to every reader and conflates the
			// metrics. Set it to 0 so the kernel delivers only the group this socket
			// explicitly joined below.
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0)
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, rcvBufBytes)
			// SO_RXQ_OVFL backs kernel_rx_drops_total; if it fails to enable,
			// that metric silently stays 0, so capture the error and log it.
			ovflErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RXQ_OVFL, 1)
			// SO_TIMESTAMPNS attaches a per-datagram kernel receive timestamp so
			// jitter is measured from true arrival spacing, not the single instant
			// a whole recvmmsg batch is drained. If it fails, pump falls back to a
			// per-batch wall-clock time, so capture the error and log it.
			tsErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMPNS, 1)
		})
	}}
	// Per-stream isolation comes from IP_MULTICAST_ALL=0 plus the group join
	// below, not from this bind address: a udp4 multicast ListenPacket binds to
	// 0.0.0.0:port whatever address is passed. The group string is kept for clear
	// error messages.
	bindAddr := net.JoinHostPort(r.cfg.Group, strconv.Itoa(r.cfg.Port))
	conn, err := lc.ListenPacket(ctx, "udp4", bindAddr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", bindAddr, err)
	}
	if ovflErr != nil {
		r.log.Error("SO_RXQ_OVFL enable failed; kernel_rx_drops_total will stay 0",
			"name", r.cfg.Name, "err", ovflErr)
	}
	if tsErr != nil {
		r.log.Error("SO_TIMESTAMPNS enable failed; jitter falls back to per-batch wall-clock",
			"name", r.cfg.Name, "err", tsErr)
	}

	pc := ipv4.NewPacketConn(conn)
	group := &net.UDPAddr{IP: net.ParseIP(r.cfg.Group)}
	if r.cfg.SourceIP != "" {
		src := &net.UDPAddr{IP: net.ParseIP(r.cfg.SourceIP)}
		if err := pc.JoinSourceSpecificGroup(ifi, group, src); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("SSM join (%s,%s): %w", r.cfg.SourceIP, r.cfg.Group, err)
		}
	} else if err := pc.JoinGroup(ifi, group); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ASM join %s: %w", r.cfg.Group, err)
	}
	return &ipv4Source{pc: pc, conn: conn}, nil
}

// ipv4Source is the production packetSource backed by a multicast socket.
type ipv4Source struct {
	pc   *ipv4.PacketConn
	conn net.PacketConn
}

// ReadBatch sets the per-call deadline and reads one recvmmsg batch.
func (s *ipv4Source) ReadBatch(ms []ipv4.Message, deadline time.Time) (int, error) {
	_ = s.pc.SetReadDeadline(deadline)
	return s.pc.ReadBatch(ms, 0)
}

// Close closes the underlying socket.
func (s *ipv4Source) Close() error { return s.conn.Close() }
