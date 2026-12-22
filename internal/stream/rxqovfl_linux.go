//go:build linux

package stream

import "golang.org/x/sys/unix"

// soRxqOvfl is the SO_RXQ_OVFL control-message type used to match the kernel's
// receive-buffer drop count.
const soRxqOvfl = unix.SO_RXQ_OVFL

// scmTimestampNS is the SCM_TIMESTAMPNS control-message type carrying the
// kernel's per-datagram receive timestamp (a unix.Timespec).
const scmTimestampNS = unix.SCM_TIMESTAMPNS
