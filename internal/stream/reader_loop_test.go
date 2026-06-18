package stream

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"

	"github.com/taihen/multiroom/internal/tsparse"
)

// timeoutError satisfies net.Error with Timeout()==true, mimicking a socket
// read deadline expiring.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// fakeStep is one scripted ReadBatch result.
type fakeStep struct {
	msgs []ipv4.Message
	n    int
	err  error
}

// fakeSource is a scriptable packetSource. After its steps are exhausted it
// invokes onEnd (used to cancel the context) and returns a timeout so pump's
// loop wakes, ticks, and then exits on the cancelled context.
type fakeSource struct {
	steps  []fakeStep
	idx    int
	onEnd  func()
	closed bool
}

func (f *fakeSource) ReadBatch(ms []ipv4.Message, _ time.Time) (int, error) {
	if f.idx >= len(f.steps) {
		if f.onEnd != nil {
			f.onEnd()
		}
		return 0, timeoutError{}
	}
	s := f.steps[f.idx]
	f.idx++
	copy(ms, s.msgs)
	return s.n, s.err
}

func (f *fakeSource) Close() error { f.closed = true; return nil }

// tsDatagram returns a minimal but valid raw-UDP/TS datagram: one 188-byte
// packet with the sync byte set, so Detect classifies it and Feed counts it.
func tsDatagram() []byte {
	dg := make([]byte, tsparse.TSPacketSize)
	dg[0] = tsparse.SyncByte
	return dg
}

// rxqOvflOOB builds a SO_RXQ_OVFL control-message blob carrying drops, encoded
// with the running platform's cmsg layout (the same layout parseRxqOvfl reads).
func rxqOvflOOB(t *testing.T, drops uint32) []byte {
	t.Helper()
	buf := make([]byte, unix.CmsgSpace(4))
	h := (*unix.Cmsghdr)(unsafe.Pointer(&buf[0]))
	h.Level = unix.SOL_SOCKET
	h.Type = int32(soRxqOvfl)
	h.SetLen(unix.CmsgLen(4))
	binary.NativeEndian.PutUint32(buf[unix.CmsgLen(0):], drops)
	return buf
}

func msgWith(dg, oob []byte) ipv4.Message {
	return ipv4.Message{Buffers: [][]byte{dg}, N: len(dg), OOB: oob, NN: len(oob)}
}

func testReader() *Reader {
	return &Reader{
		stats: &tsparse.Stats{},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		table: time.Second,
	}
}

// TestPumpRxqOvflDeltaMonotonic is the property no prior test covered: the
// SO_RXQ_OVFL accounting must add only non-negative deltas. The first observed
// cumulative value seeds the baseline (no add); subsequent values add the delta.
func TestPumpRxqOvflDeltaMonotonic(t *testing.T) {
	r := testReader()
	ctx, cancel := context.WithCancel(context.Background())

	dg := tsDatagram()
	src := &fakeSource{
		onEnd: cancel,
		steps: []fakeStep{
			{msgs: []ipv4.Message{msgWith(dg, rxqOvflOOB(t, 10))}, n: 1}, // seed baseline=10
			{msgs: []ipv4.Message{msgWith(dg, rxqOvflOOB(t, 25))}, n: 1}, // +15
		},
	}

	if err := r.pump(ctx, src, tsparse.NewParser(r.stats, time.Second)); err != nil {
		t.Fatalf("pump returned error: %v", err)
	}

	snap := r.stats.Snapshot()
	if got := snap.KernelRxDrops; got != 15 {
		t.Errorf("KernelRxDrops = %d, want 15 (seed 10, then +15)", got)
	}
	if got := snap.Datagrams; got != 2 {
		t.Errorf("Datagrams = %d, want 2", got)
	}
}

// TestPumpReturnsReadError verifies a non-timeout error propagates so Run can
// trigger backoff/reconnect, rather than being swallowed.
func TestPumpReturnsReadError(t *testing.T) {
	r := testReader()
	want := io.ErrUnexpectedEOF
	src := &fakeSource{steps: []fakeStep{{err: want}}}

	if err := r.pump(context.Background(), src, tsparse.NewParser(r.stats, time.Second)); err != want {
		t.Fatalf("pump error = %v, want %v", err, want)
	}
}

// TestPumpTimeoutKeepsLooping verifies a read timeout does not return an error:
// pump must keep ticking through silence until the context is cancelled.
func TestPumpTimeoutKeepsLooping(t *testing.T) {
	r := testReader()
	ctx, cancel := context.WithCancel(context.Background())
	// No scripted steps => every ReadBatch cancels then returns a timeout.
	src := &fakeSource{onEnd: cancel}

	if err := r.pump(ctx, src, tsparse.NewParser(r.stats, time.Second)); err != nil {
		t.Fatalf("pump returned error on timeout path: %v", err)
	}
}

// TestParseRxqOvfl checks the control-message decoder directly.
func TestParseRxqOvfl(t *testing.T) {
	got, ok := parseRxqOvfl(rxqOvflOOB(t, 4242))
	if !ok || got != 4242 {
		t.Fatalf("parseRxqOvfl = (%d, %v), want (4242, true)", got, ok)
	}
	if _, ok := parseRxqOvfl([]byte{1, 2, 3}); ok {
		t.Errorf("parseRxqOvfl(garbage) = true, want false")
	}
}
