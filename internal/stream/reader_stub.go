//go:build !linux

// Package stream captures multicast TS datagrams (linux-only); this stub builds elsewhere.
package stream

import (
	"context"
	"log/slog"
	"time"

	"github.com/taihen/multiroom/internal/config"
	"github.com/taihen/multiroom/internal/tsparse"
)

// Reader is a no-op outside linux so the module builds on dev machines (macOS).
type Reader struct{ stats *tsparse.Stats }

// NewReader returns a no-op reader (multicast capture is linux-only).
func NewReader(_ config.Stream, _ string, _ time.Duration, _ *slog.Logger) *Reader {
	return &Reader{stats: &tsparse.Stats{}}
}

// Stats returns the live stats pointer.
func (r *Reader) Stats() *tsparse.Stats { return r.stats }

// Run blocks until ctx is cancelled; the stub captures nothing.
func (r *Reader) Run(ctx context.Context) { <-ctx.Done() }
