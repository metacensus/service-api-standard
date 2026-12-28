package analysis

import (
	"context"
	"log/slog"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// reapGrace is how long an Analysis stays Running before the reaper asks
// after its workflow: long enough for CreateAnalysis to start it.
const reapGrace = 5 * time.Minute

const reapInterval = time.Minute

const reapPage = 100

// describeTimeout bounds one ask after a workflow.
const describeTimeout = 10 * time.Second

const ended = "the analysis ended without a result, and the cause is unknown. It may not be the spec, so try running the analysis again"

// RunningAnalyses is the store the reaper lists Analyses from and posts them
// Failed to.
type RunningAnalyses interface {
	// ListRunningAnalyses returns, across topics, at most limit Analyses
	// still Running whose record was recorded before cutoff, with ids after
	// afterID, in id order.
	ListRunningAnalyses(ctx context.Context, cutoff time.Time, afterID string, limit int) ([]*v1.Analysis, error)
	AnalysisRunner(ctx context.Context, topicID, analysisID string) (string, error)
	UpdateAnalysis(ctx context.Context, callerID string, record *v1.Analysis) error
}

// Workflows asks Temporal after each Analysis's workflow.
type Workflows interface {
	// Gone reports whether the Analysis's workflow has ended, or never
	// started.
	Gone(ctx context.Context, analysisID string) (bool, error)
}

// Reaper posts Failed, as its runner, each Analysis still Running past
// reapGrace whose workflow is gone, so its worker's reach ends with it.
type Reaper struct {
	Analyses  RunningAnalyses
	Workflows Workflows
	Now       func() time.Time
	Logger    *slog.Logger
}

// Run reaps at once, then every reapInterval, until ctx ends.
func (r *Reaper) Run(ctx context.Context) {
	ticker := time.NewTicker(reapInterval)
	defer ticker.Stop()
	for {
		r.reap(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reap fails each Analysis Running past reapGrace whose workflow is gone. A
// failure is logged, and the next reap tries again.
func (r *Reaper) reap(ctx context.Context) {
	cutoff := r.Now().Add(-reapGrace)
	after := ""
	for {
		page, err := r.Analyses.ListRunningAnalyses(ctx, cutoff, after, reapPage)
		if err != nil {
			r.Logger.WarnContext(ctx, "the running analyses were not listed", slog.String("event", "analysis_reap_unlisted"), slog.String("error", err.Error()))
			return
		}
		for _, a := range page {
			r.reapOne(ctx, a)
		}
		if len(page) < reapPage {
			return
		}
		after = page[len(page)-1].GetId()
	}
}

func (r *Reaper) reapOne(ctx context.Context, record *v1.Analysis) {
	describeCtx, cancel := context.WithTimeout(ctx, describeTimeout)
	gone, err := r.Workflows.Gone(describeCtx, record.GetId())
	cancel()
	if err != nil {
		r.Logger.WarnContext(ctx, "the analysis's workflow was not described", slog.String("event", "analysis_reap_undescribed"),
			slog.String("analysis_id", record.GetId()), slog.String("error", err.Error()))
		return
	}
	if !gone {
		return
	}
	runner, err := r.Analyses.AnalysisRunner(ctx, record.GetTopicId(), record.GetId())
	if err != nil {
		r.Logger.WarnContext(ctx, "the analysis was not posted failed", slog.String("event", "analysis_reap_unposted"),
			slog.String("analysis_id", record.GetId()), slog.String("error", err.Error()))
		return
	}
	failed := proto.Clone(record).(*v1.Analysis)
	failed.Recorded = timestamppb.New(r.Now())
	failed.Status = v1.Analysis_Failed
	failed.Error = ended
	switch err := r.Analyses.UpdateAnalysis(ctx, runner, failed); {
	case err == nil:
		r.Logger.InfoContext(ctx, "the analysis's workflow ended without a result", slog.String("event", "analysis_reaped"), slog.String("analysis_id", record.GetId()))
	case store.KindOf(err) == store.Finished:
		// The worker posted between the list and the post.
	default:
		r.Logger.WarnContext(ctx, "the analysis was not posted failed", slog.String("event", "analysis_reap_unposted"),
			slog.String("analysis_id", record.GetId()), slog.String("error", err.Error()))
	}
}
