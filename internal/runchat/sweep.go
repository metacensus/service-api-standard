package runchat

import (
	"context"
	"log/slog"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
)

const (
	// sweepMinAge is how long a member's message waits for its agent before
	// the sweep wakes it again: long enough for the send's own wake to land.
	sweepMinAge = 2 * time.Minute
	// sweepMaxAge is how long the sweep keeps waking for a message; past it
	// the member sends again.
	sweepMaxAge   = 30 * time.Minute
	sweepInterval = time.Minute
	sweepPage     = 100
)

// Unanswered is the store the sweep lists from.
type Unanswered interface {
	// ListUnansweredRunChatMessages returns, across runs, at most limit
	// member messages recorded from from to to, inclusive, that are the
	// newest member message of their conversation and have no agent reply,
	// in (recorded, run, member, seq) order after the message after, or from the start
	// when after is nil.
	ListUnansweredRunChatMessages(ctx context.Context, from, to time.Time, after *v1.RunChatMessage, limit int) ([]*v1.RunChatMessage, error)
}

// Sweeper wakes the agent for each member message it has not answered. Every
// replica sweeps: a wake the agent has already seen is a no-op, as it reads
// each message once, by its seq.
type Sweeper struct {
	Messages Unanswered
	Agent    Agent
	Now      func() time.Time
	Logger   *slog.Logger
}

// Run sweeps at once, then every sweepInterval, until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		s.sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweep wakes the agent for each unanswered message in the window. A failure
// is logged, and the next sweep tries again.
func (s *Sweeper) sweep(ctx context.Context) {
	now := s.Now()
	from, to := now.Add(-sweepMaxAge), now.Add(-sweepMinAge)
	var after *v1.RunChatMessage
	for {
		page, err := s.Messages.ListUnansweredRunChatMessages(ctx, from, to, after, sweepPage)
		if err != nil {
			s.Logger.WarnContext(ctx, "the unanswered run chat messages were not listed", slog.String("event", "run_chat_sweep_unlisted"), slog.String("error", err.Error()))
			return
		}
		for _, record := range page {
			wakeCtx, cancel := context.WithTimeout(ctx, wakeTimeout)
			if err := s.Agent.Wake(wakeCtx, record); err != nil {
				logUnwoken(s.Logger, record, err)
			}
			cancel()
		}
		if len(page) < sweepPage {
			return
		}
		after = page[len(page)-1]
	}
}
