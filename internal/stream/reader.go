// Package stream joins multicast groups and feeds datagrams to a tsparse.Parser.
//
// The socket setup (dial) is linux-only and lives in reader_linux.go. The
// read/account/tick orchestration (pump) makes no OS calls and lives here so it
// builds and is unit-testable on any platform via a fake packetSource.
package stream

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"time"
	"unsafe"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"

	"github.com/taihen/multiroom/internal/config"
	"github.com/taihen/multiroom/internal/tsparse"
)

const (
	rcvBufBytes = 8 << 20 // 8 MiB SO_RCVBUF request (capped by net.core.rmem_max)
	batchSize   = 64      // datagrams per recvmmsg
	readMTU     = 2048
	// oobBytes holds two ancillary messages per datagram: SO_RXQ_OVFL (uint32)
	// and SCM_TIMESTAMPNS (a Timespec), each with its own cmsghdr. 128 bytes is
	// comfortable headroom over the ~56 bytes the pair needs on 64-bit.
	oobBytes = 128
)

// Reader owns one stream's socket and parser. The parser is long-lived: it
// survives socket reconnects so its time-based metrics (bitrate, PAT/PMT
// freshness) keep advancing while the read loop is in backoff. Only the
// link-layer baseline is reset per reconnect, via parser.ResetLink.
type Reader struct {
	cfg         config.Stream
	stats       *tsparse.Stats
	parser      *tsparse.Parser
	iface       string
	rejoinAfter time.Duration // re-dial after this much datagram silence; 0 disables
	log         *slog.Logger
}

// NewReader constructs a reader; Stats is exposed for the collector.
func NewReader(cfg config.Stream, iface string, table, rejoinAfter time.Duration, log *slog.Logger) *Reader {
	st := &tsparse.Stats{}
	return &Reader{
		cfg:         cfg,
		stats:       st,
		parser:      tsparse.NewParser(st, table),
		iface:       iface,
		rejoinAfter: rejoinAfter,
		log:         log,
	}
}

// errSilentRejoin signals that no datagrams arrived within rejoinAfter, so the
// socket (and its IGMP group membership) should be rebuilt. It is a deliberate
// recovery, NOT a join failure: Run re-dials immediately without backoff and
// without incrementing join_errors_total.
var errSilentRejoin = errors.New("silence timeout: forcing multicast re-join")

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

	// Track datagram progress so prolonged silence can force a re-join. A fresh
	// socket counts as progress so we don't re-dial instantly on a slow start.
	lastProgress := time.Now()

	for ctx.Err() == nil {
		n, err := src.ReadBatch(ms, time.Now().Add(time.Second))
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				// Brief silence is fine; the central ticker keeps metrics fresh.
				// But a prolonged gap usually means the switch-side IGMP
				// membership was dropped — re-dial to re-issue the join.
				if r.rejoinAfter > 0 && time.Since(lastProgress) > r.rejoinAfter {
					return errSilentRejoin
				}
				continue
			}
			return err
		}
		if n > 0 {
			lastProgress = time.Now()
		}
		// batchTime is the wall-clock fallback used only when the kernel did not
		// attach a per-datagram SCM_TIMESTAMPNS (option disabled or unsupported).
		batchTime := time.Now()
		for i := range n {
			arrival := batchTime
			if ms[i].NN > 0 {
				drops, haveDrops, rxTime, haveTime := parseOOB(ms[i].OOB[:ms[i].NN])
				if haveTime {
					// Per-datagram kernel timestamp: recvmmsg delivers a whole
					// batch at once, so a single Go-side time.Now() would collapse
					// every datagram's arrival to one instant and corrupt the RFC
					// 3550 interarrival jitter. The kernel timestamp preserves the
					// true spacing.
					arrival = rxTime
				}
				if haveDrops {
					if haveLast && drops >= lastDrops {
						r.stats.KernelRxDrops.Add(uint64(drops - lastDrops))
					}
					lastDrops, haveLast = drops, true
				}
			}
			r.parser.Feed(arrival, ms[i].Buffers[0][:ms[i].N])
		}
	}
	return nil
}

// parseOOB walks a datagram's ancillary-data blob once, extracting both control
// messages the socket may carry: the cumulative SO_RXQ_OVFL drop count and the
// SCM_TIMESTAMPNS kernel receive timestamp. A single walk keeps the per-datagram
// hot path to one ParseSocketControlMessage call.
//
// SO_RXQ_OVFL is attached only to the first datagram after a receive-buffer
// overflow; SCM_TIMESTAMPNS is attached to every datagram once enabled.
func parseOOB(oob []byte) (drops uint32, haveDrops bool, rxTime time.Time, haveTime bool) {
	cmsgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return 0, false, time.Time{}, false
	}
	for _, c := range cmsgs {
		if c.Header.Level != unix.SOL_SOCKET {
			continue
		}
		switch int(c.Header.Type) {
		case soRxqOvfl:
			if len(c.Data) >= 4 {
				drops, haveDrops = binary.NativeEndian.Uint32(c.Data), true
			}
		case scmTimestampNS:
			if len(c.Data) >= int(unsafe.Sizeof(unix.Timespec{})) {
				ts := (*unix.Timespec)(unsafe.Pointer(&c.Data[0]))
				sec, nsec := ts.Unix()
				rxTime, haveTime = time.Unix(sec, nsec), true
			}
		}
	}
	return drops, haveDrops, rxTime, haveTime
}
