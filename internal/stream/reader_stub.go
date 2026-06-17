//go:build !linux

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

func NewReader(_ config.Stream, _ string, _ time.Duration, _ *slog.Logger) *Reader {
	return &Reader{stats: &tsparse.Stats{}}
}
func (r *Reader) Stats() *tsparse.Stats { return r.stats }
func (r *Reader) Run(ctx context.Context) { <-ctx.Done() }
