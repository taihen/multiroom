//go:build linux

package stream

import "golang.org/x/sys/unix"

// soRxqOvfl is the SO_RXQ_OVFL control-message type used to match the kernel's
// receive-buffer drop count.
const soRxqOvfl = unix.SO_RXQ_OVFL
