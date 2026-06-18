//go:build linux && integration

// Package stream's only end-to-end coverage of the OS capture path. Every other
// test drives pump through a fake packetSource (reader_loop_test.go), so the
// real dial/JoinGroup/recvmmsg/cmsg chain — the code that decides whether the
// probe sees any traffic at all — is otherwise untested. These tests open a real
// multicast socket on the loopback interface, send real UDP/RTP TS datagrams,
// and assert the resulting metrics through the real Collector.
//
// Run with: go test -race -tags=integration ./internal/stream/...
//
// They are tagged out of the default build so a runner that forbids multicast on
// lo never breaks `go test ./...`; where multicast setup is impossible the tests
// t.Skip rather than fail.
package stream

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"golang.org/x/net/ipv4"

	"github.com/taihen/multiroom/internal/collector"
	"github.com/taihen/multiroom/internal/config"
	"github.com/taihen/multiroom/internal/tsparse"
)

const (
	testGroup = "239.255.77.1"
	testPort  = 56123
)

// tsPayload returns sevenpacket (7 × 188 = 1316-byte) TS payload, the standard
// IPTV datagram size. Each packet carries a valid sync byte on PID 0x100 with a
// payload-only adaptation field, so Detect classifies it and walkTS counts every
// packet.
func tsPayload() []byte {
	const packets = 7
	b := make([]byte, packets*tsparse.TSPacketSize)
	for i := 0; i < len(b); i += tsparse.TSPacketSize {
		b[i] = tsparse.SyncByte
		b[i+1] = 0x01 // PID high bits => PID 0x100, PUSI clear
		b[i+2] = 0x00
		b[i+3] = 0x10 | byte((i/tsparse.TSPacketSize)&0x0f) // payload only, advancing CC
	}
	return b
}

// rtpDatagram wraps tsPayload in a 12-byte RTP header (version 2, payload type
// 33 = MP2T) so Detect classifies it as TransportRTP and feedRTP runs.
func rtpDatagram(seq uint16, ts uint32) []byte {
	hdr := make([]byte, 12)
	hdr[0] = 0x80 // version 2, no padding/extension/CSRC
	hdr[1] = 33   // static payload type for MPEG-2 TS (RFC 3551)
	binary.BigEndian.PutUint16(hdr[2:], seq)
	binary.BigEndian.PutUint32(hdr[4:], ts)
	return append(hdr, tsPayload()...)
}

// multicastSender opens a UDP socket pinned to lo with loopback delivery on, so
// datagrams it writes to the group are looped back to a receiver joined on lo.
func multicastSender(t *testing.T, ifi *net.Interface) (*ipv4.PacketConn, *net.UDPAddr) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		t.Skipf("cannot open sender socket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	pc := ipv4.NewPacketConn(conn)
	if err := pc.SetMulticastInterface(ifi); err != nil {
		t.Skipf("cannot pin sender to %s: %v", ifi.Name, err)
	}
	if err := pc.SetMulticastLoopback(true); err != nil {
		t.Skipf("cannot enable multicast loopback: %v", err)
	}
	return pc, &net.UDPAddr{IP: net.ParseIP(testGroup), Port: testPort}
}

func loopbackIface(t *testing.T) *net.Interface {
	t.Helper()
	ifi, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skipf("no loopback interface: %v", err)
	}
	if ifi.Flags&net.FlagMulticast == 0 {
		t.Skip("loopback interface does not support multicast")
	}
	return ifi
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// runReader starts a real Reader against the test group on lo and returns it.
func runReader(t *testing.T) *Reader {
	t.Helper()
	st := config.Stream{Name: "lo_test", Group: testGroup, Port: testPort, ChannelLabel: "Loopback"}
	r := NewReader(st, "lo", time.Second, 0, testLogger())

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.Run(ctx)
	return r
}

// sendUntilSeen blasts payloads at the group until the reader records at least
// one datagram or the deadline passes. Returns how many it sent.
func sendUntilSeen(t *testing.T, send func(int) error, r *Reader) int {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		if err := send(i); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
		if r.Stats().Snapshot().Datagrams > 0 {
			return i + 1
		}
	}
	return 0
}

// TestLoopbackCaptureUDP proves the full real path: dial (group bind + ASM join +
// setsockopts) -> recvmmsg -> parseOOB -> parser -> Collector, for raw UDP/TS.
func TestLoopbackCaptureUDP(t *testing.T) {
	ifi := loopbackIface(t)
	r := runReader(t)
	pc, dst := multicastSender(t, ifi)

	payload := tsPayload()
	sent := sendUntilSeen(t, func(int) error {
		_, err := pc.WriteTo(payload, nil, dst)
		return err
	}, r)
	if sent == 0 {
		t.Fatal("no datagrams captured via real socket: dial/join/recvmmsg path is broken")
	}

	snap := r.Stats().Snapshot()
	if snap.TSPackets == 0 {
		t.Fatalf("datagrams arrived (%d) but no TS packets parsed", snap.Datagrams)
	}
	if snap.SyncLoss != 0 {
		t.Errorf("clean stream reported %d sync losses", snap.SyncLoss)
	}
	if snap.Transport != tsparse.TransportUDP {
		t.Errorf("transport = %v, want udp", snap.Transport)
	}

	assertStreamUp(t, r, "udp")
}

// TestLoopbackCaptureRTP proves the RTP branch end to end, including that
// in-order sequence numbers produce zero loss.
func TestLoopbackCaptureRTP(t *testing.T) {
	ifi := loopbackIface(t)
	r := runReader(t)
	pc, dst := multicastSender(t, ifi)

	var seq uint16
	var ts uint32
	sent := sendUntilSeen(t, func(int) error {
		seq++
		ts += 3000
		_, err := pc.WriteTo(rtpDatagram(seq, ts), nil, dst)
		return err
	}, r)
	if sent == 0 {
		t.Fatal("no RTP datagrams captured via real socket")
	}

	snap := r.Stats().Snapshot()
	if snap.Transport != tsparse.TransportRTP {
		t.Fatalf("transport = %v, want rtp", snap.Transport)
	}
	if snap.RTPLost != 0 {
		t.Errorf("in-order RTP stream reported %d lost packets", snap.RTPLost)
	}

	assertStreamUp(t, r, "rtp")
}

// assertStreamUp runs the real Collector against the live reader stats and checks
// the stream reads up with the expected transport label.
func assertStreamUp(t *testing.T, r *Reader, wantType string) {
	t.Helper()
	src := collector.StaticSource{
		{Name: "lo_test", Group: testGroup, Label: "Loopback", Stats: r.Stats()},
	}
	c := collector.New(src, time.Minute, time.Now)
	out, err := testutil.CollectAndFormat(c, expfmt.TypeTextPlain,
		"multiroom_stream_up", "multiroom_transport_info")
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	wantUp := `multiroom_stream_up{channel="Loopback",name="lo_test"} 1`
	if !strings.Contains(got, wantUp) {
		t.Errorf("stream not up via Collector:\n%s", got)
	}
	wantTransport := `type="` + wantType + `"`
	if !strings.Contains(got, wantTransport) {
		t.Errorf("transport_info missing %s:\n%s", wantTransport, got)
	}
}
