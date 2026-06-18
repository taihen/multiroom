//go:build linux

package stream

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// buildOvflCmsg crafts a single SO_RXQ_OVFL ancillary message carrying val,
// laid out exactly as the kernel delivers it via recvmmsg.
func buildOvflCmsg(level, typ int32, val uint32) []byte {
	buf := make([]byte, unix.CmsgSpace(4))
	h := (*unix.Cmsghdr)(unsafe.Pointer(&buf[0]))
	h.Level = level
	h.Type = typ
	h.SetLen(unix.CmsgLen(4))
	binary.NativeEndian.PutUint32(buf[unix.CmsgLen(0):], val)
	return buf
}

func TestParseRxOvfl(t *testing.T) {
	got, ok := parseRxOvfl(buildOvflCmsg(unix.SOL_SOCKET, unix.SO_RXQ_OVFL, 42))
	if !ok || got != 42 {
		t.Fatalf("valid cmsg: got (%d, %v), want (42, true)", got, ok)
	}
}

func TestParseRxOvflRejectsOtherTypes(t *testing.T) {
	if _, ok := parseRxOvfl(buildOvflCmsg(unix.SOL_SOCKET, unix.SO_TIMESTAMP, 7)); ok {
		t.Fatal("non-overflow cmsg should not be parsed as a drop count")
	}
}

func TestParseRxOvflEmpty(t *testing.T) {
	if _, ok := parseRxOvfl(nil); ok {
		t.Fatal("empty OOB should yield ok=false")
	}
}
