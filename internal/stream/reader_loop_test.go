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
// loop wakes and then exits on the cancelled context.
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

// tsnsOOB builds a SCM_TIMESTAMPNS control-message blob carrying when, encoded
// with the running platform's cmsg + Timespec layout (the same layout parseOOB
// reads). NsecToTimespec keeps the Timespec field widths correct on 32- and
// 64-bit alike.
func tsnsOOB(t *testing.T, when time.Time) []byte {
	t.Helper()
	sz := int(unsafe.Sizeof(unix.Timespec{}))
	buf := make([]byte, unix.CmsgSpace(sz))
	h := (*unix.Cmsghdr)(unsafe.Pointer(&buf[0]))
	h.Level = unix.SOL_SOCKET
	h.Type = int32(scmTimestampNS)
	h.SetLen(unix.CmsgLen(sz))
	ts := unix.NsecToTimespec(when.UnixNano())
	*(*unix.Timespec)(unsafe.Pointer(&buf[unix.CmsgLen(0)])) = ts
	return buf
}

func msgWith(dg, oob []byte) ipv4.Message {
	return ipv4.Message{Buffers: [][]byte{dg}, N: len(dg), OOB: oob, NN: len(oob)}
}

func testReader() *Reader {
	st := &tsparse.Stats{}
	return &Reader{
		stats:  st,
		parser: tsparse.NewParser(st, time.Second),
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// TestPumpSilenceForcesRejoin verifies that, with rejoinAfter set, a stream that
// only ever times out (no datagrams) makes pump return errSilentRejoin so Run
// can rebuild the socket and re-issue the IGMP join. A nanosecond threshold trips
// on the very first timeout.
func TestPumpSilenceForcesRejoin(t *testing.T) {
	r := testReader()
	r.rejoinAfter = time.Nanosecond

	// No scripted steps => every ReadBatch returns a timeout, never progress.
	src := &fakeSource{}

	if err := r.pump(context.Background(), src); err != errSilentRejoin {
		t.Fatalf("pump error = %v, want errSilentRejoin", err)
	}
}

// TestPumpSilenceDisabledKeepsLooping verifies that with rejoinAfter == 0 the
// watchdog is off: silence loops forever (until ctx cancel), never re-joining.
func TestPumpSilenceDisabledKeepsLooping(t *testing.T) {
	r := testReader() // rejoinAfter defaults to 0 == disabled
	ctx, cancel := context.WithCancel(context.Background())
	src := &fakeSource{onEnd: cancel}

	if err := r.pump(ctx, src); err != nil {
		t.Fatalf("pump returned %v, want nil (silence must not re-join when disabled)", err)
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

	if err := r.pump(ctx, src); err != nil {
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

	if err := r.pump(context.Background(), src); err != want {
		t.Fatalf("pump error = %v, want %v", err, want)
	}
}

// TestPumpTimeoutKeepsLooping verifies a read timeout does not return an error:
// pump must keep looping through silence until the context is cancelled.
func TestPumpTimeoutKeepsLooping(t *testing.T) {
	r := testReader()
	ctx, cancel := context.WithCancel(context.Background())
	// No scripted steps => every ReadBatch cancels then returns a timeout.
	src := &fakeSource{onEnd: cancel}

	if err := r.pump(ctx, src); err != nil {
		t.Fatalf("pump returned error on timeout path: %v", err)
	}
}

// TestParseOOBDrops checks the SO_RXQ_OVFL branch of the combined decoder.
func TestParseOOBDrops(t *testing.T) {
	got, ok, _, _ := parseOOB(rxqOvflOOB(t, 4242))
	if !ok || got != 4242 {
		t.Fatalf("parseOOB drops = (%d, %v), want (4242, true)", got, ok)
	}
	if _, ok, _, _ := parseOOB([]byte{1, 2, 3}); ok {
		t.Errorf("parseOOB(garbage) reported drops, want none")
	}
}

// TestParseOOBTimestamp checks the SCM_TIMESTAMPNS branch round-trips to the
// nanosecond.
func TestParseOOBTimestamp(t *testing.T) {
	want := time.Unix(1_700_000_000, 123_456_789)
	_, _, got, ok := parseOOB(tsnsOOB(t, want))
	if !ok {
		t.Fatal("parseOOB reported no timestamp")
	}
	if !got.Equal(want) {
		t.Errorf("parseOOB timestamp = %v, want %v", got.UnixNano(), want.UnixNano())
	}
}

// TestPumpUsesKernelTimestamp verifies pump stamps Feed with the per-datagram
// kernel receive time (SCM_TIMESTAMPNS), not a Go-side batch clock, so that the
// last-packet time — and the jitter spacing built from it — reflects true
// arrival. Observed via LastPacketUnixNano.
func TestPumpUsesKernelTimestamp(t *testing.T) {
	r := testReader()
	ctx, cancel := context.WithCancel(context.Background())

	kernelTime := time.Unix(1_700_000_000, 42)
	src := &fakeSource{
		onEnd: cancel,
		steps: []fakeStep{
			{msgs: []ipv4.Message{msgWith(tsDatagram(), tsnsOOB(t, kernelTime))}, n: 1},
		},
	}

	if err := r.pump(ctx, src); err != nil {
		t.Fatalf("pump returned error: %v", err)
	}
	if got := r.stats.Snapshot().LastPacketUnixNano; got != kernelTime.UnixNano() {
		t.Errorf("LastPacketUnixNano = %d, want kernel time %d", got, kernelTime.UnixNano())
	}
}
