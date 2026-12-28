package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/metacensus/library-api/go/valkey"
	"golang.org/x/time/rate"
)

// pace is the Wait of a provider's calls, name, at perSecond across every
// replica, through the store's shared Pacer. While the store cannot answer,
// this replica paces at its share, perSecond divided by replicas.
func pace(store *valkey.Client, name string, perSecond rate.Limit, replicas int, logger *slog.Logger) func(context.Context) error {
	share := newFallback(name, perSecond, replicas, logger)
	return valkey.NewPacer(store, name, time.Duration(float64(time.Second)/float64(perSecond)), share.Wait).Wait
}

// newFallback paces provider at this replica's share of perSecond.
func newFallback(provider string, perSecond rate.Limit, replicas int, logger *slog.Logger) *fallback {
	return &fallback{provider: provider, limiter: rate.NewLimiter(perSecond/rate.Limit(replicas), 1), logger: logger, now: time.Now}
}

// fallback paces one replica's calls to a provider while the shared Pacer's
// store cannot answer. It counts each call it paces, and logs the count at
// most once a minute.
type fallback struct {
	provider string
	limiter  *rate.Limiter
	logger   *slog.Logger
	now      func() time.Time

	calls   atomic.Uint64
	lastLog atomic.Int64 // when the count was last logged, in Unix nanoseconds
}

func (f *fallback) Wait(ctx context.Context) error {
	n := f.calls.Add(1)
	now := f.now().UnixNano()
	if last := f.lastLog.Load(); now-last >= int64(time.Minute) && f.lastLog.CompareAndSwap(last, now) {
		f.logger.WarnContext(ctx, "the pacing store is unavailable; pacing at this replica's share of the rate",
			slog.String("event", "provider_pacing_fallback"), slog.String("provider", f.provider),
			slog.Float64("per_second", float64(f.limiter.Limit())), slog.Uint64("fallbacks", n))
	}
	return f.limiter.Wait(ctx)
}
