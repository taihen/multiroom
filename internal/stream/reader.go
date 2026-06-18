// Package stream joins multicast groups and feeds datagrams to a tsparse.Parser.
//
// The socket setup (dial) is linux-only and lives in reader_linux.go. The
// read/account/tick orchestration (pump) makes no OS calls and lives here so it
// builds and is unit-testable on any platform via a fake packetSource.
package stream

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net"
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

// Reader owns one stream's socket and parser. The parser is long-lived: it
// survives socket reconnects so its time-based metrics (bitrate, PAT/PMT
// freshness) keep advancing while the read loop is in backoff. Only the
// link-layer baseline is reset per reconnect, via parser.ResetLink.
type Reader struct {
	cfg    config.Stream
	stats  *tsparse.Stats
	parser *tsparse.Parser
	iface  string
	log    *slog.Logger
}

// NewReader constructs a reader; Stats is exposed for the collector.
func NewReader(cfg config.Stream, iface string, table time.Duration, log *slog.Logger) *Reader {
	st := &tsparse.Stats{}
	return &Reader{cfg: cfg, stats: st, parser: tsparse.NewParser(st, table), iface: iface, log: log}
}

// Stats returns the live stats pointer.
func (r *Reader) Stats() *tsparse.Stats { return r.stats }

// Parser returns the long-lived parser so the supervisor's central ticker can
// drive Tick independently of this reader's socket state.
func (r *Reader) Parser() *tsparse.Parser { return r.parser }

// packetSource abstracts the multicast socket so pump can be driven by a fake in
// tests on any platform. The production impl (ipv4Source, linux-only) wraps an
// *ipv4.PacketConn; tests supply canned batches and synthetic SO_RXQ_OVFL OOB.
type packetSource interface {
	// ReadBatch fills ms with received datagrams (and OOB control data) and
	// returns the count populated. A read timeout must be reported as a
	// net.Error whose Timeout() is true.
	ReadBatch(ms []ipv4.Message, deadline time.Time) (int, error)
	Close() error
}

// makeMessages allocates one recvmmsg batch: batchSize datagrams of readMTU,
// each with room for one SO_RXQ_OVFL ancillary message.
func makeMessages() []ipv4.Message {
	ms := make([]ipv4.Message, batchSize)
	for i := range ms {
		ms[i].Buffers = [][]byte{make([]byte, readMTU)}
		ms[i].OOB = make([]byte, oobBytes)
	}
	return ms
}

// pump is the orchestration loop. It makes no OS calls, so it is fully testable
// with a fake packetSource. It reads batches, feeds each datagram to the parser,
// and folds SO_RXQ_OVFL drop deltas into the counter. It does NOT fire Tick:
// cadence is owned by the supervisor's central ticker so time-based metrics keep
// advancing even while this loop is in backoff. The per-read deadline still
// bounds how long a silent stream blocks before re-checking ctx.
func (r *Reader) pump(ctx context.Context, src packetSource) error {
	ms := makeMessages()

	// Per-socket overflow accounting. SO_RXQ_OVFL reports a cumulative drop
	// count since the socket was opened; it resets to 0 when the socket is
	// reopened on error. We track deltas against the last seen value so the
	// exported counter stays monotonic across reconnects.
	var lastDrops uint32
	var haveLast bool

	for ctx.Err() == nil {
		n, err := src.ReadBatch(ms, time.Now().Add(time.Second))
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue // silence is fine; the central ticker keeps metrics fresh
			}
			return err
		}
		now := time.Now()
		for i := range n {
			r.parser.Feed(now, ms[i].Buffers[0][:ms[i].N])
			if ms[i].NN > 0 {
				if d, ok := parseRxqOvfl(ms[i].OOB[:ms[i].NN]); ok {
					if haveLast && d >= lastDrops {
						r.stats.KernelRxDrops.Add(uint64(d - lastDrops))
					}
					lastDrops, haveLast = d, true
				}
			}
		}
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
		if c.Header.Level == unix.SOL_SOCKET && int(c.Header.Type) == soRxqOvfl &&
			len(c.Data) >= 4 {
			return binary.NativeEndian.Uint32(c.Data), true
		}
	}
	return 0, false
}
