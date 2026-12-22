//go:build !linux

package stream

// Multicast capture is linux-only; this stub provides a no-op Run so the module
// builds on dev machines (e.g. macOS). The cross-platform read loop (pump in
// reader.go) is still unit-testable everywhere via a fake packetSource.

import "context"

// Run blocks until ctx is cancelled; the stub captures nothing.
func (r *Reader) Run(ctx context.Context) { <-ctx.Done() }
