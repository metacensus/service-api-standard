package analysis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const reapWorker = "system:serviceaccount:staging:stats-agent"

var errUnavailable = errors.New("unavailable")

// running holds Running Analyses as Postgres does, and the posts made to them.
type running struct {
	records []*v1.Analysis
	// postErr answers every post.
	postErr error
	posts   []*v1.Analysis
	callers []string
}

func (r *running) ListRunningAnalyses(_ context.Context, cutoff time.Time, afterID string, limit int) ([]*v1.Analysis, error) {
	var out []*v1.Analysis
	for _, a := range r.records {
		if a.GetRecorded().AsTime().Before(cutoff) && a.GetId() > afterID {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b *v1.Analysis) int { return strings.Compare(a.GetId(), b.GetId()) })
	return out[:min(limit, len(out))], nil
}

func (r *running) UpdateAnalysis(_ context.Context, caller string, record *v1.Analysis) error {
	if r.postErr != nil {
		return r.postErr
	}
	r.posts, r.callers = append(r.posts, record), append(r.callers, caller)
	return nil
}

// workflows answers every Gone alike, and records whom it was asked about.
type workflows struct {
	gone  bool
	err   error
	asked []string
}

func (w *workflows) Gone(_ context.Context, analysisID string) (bool, error) {
	w.asked = append(w.asked, analysisID)
	return w.gone, w.err
}

func TestReaper_Reap(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		// n Analyses, each recorded age ago.
		n          int
		age        time.Duration
		gone       bool
		describe   error
		post       error
		wantAsked  int
		wantPosted int
		wantEvent  string
	}{
		{"success - a gone workflow's Analysis is posted Failed", 1, ReapGrace + time.Second, true, nil, nil, 1, 1, "analysis_reaped"},
		{"success - every page is read", reapPage + 1, time.Hour, true, nil, nil, reapPage + 1, reapPage + 1, "analysis_reaped"},
		{"success - a running workflow's Analysis is left Running", 1, time.Hour, false, nil, nil, 1, 0, ""},
		{"success - an Analysis within the grace is not asked after", 1, ReapGrace - time.Second, true, nil, nil, 0, 0, ""},
		{"success - the worker posted first", 1, time.Hour, true, nil, store.Finished, 1, 0, ""},
		{"error - the workflow is not described", 1, time.Hour, false, errUnavailable, nil, 1, 0, "analysis_reap_undescribed"},
		{"error - the post fails", 1, time.Hour, true, nil, errUnavailable, 1, 0, "analysis_reap_unposted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := &running{postErr: tc.post}
			for i := range tc.n {
				as.records = append(as.records, &v1.Analysis{Id: fmt.Sprintf("analysis:%03d", i), TopicId: "topc:1", AnalysisSpecId: "analysisspec:1",
					Recorded: timestamppb.New(now.Add(-tc.age)), Status: v1.Analysis_Running})
			}
			wf := &workflows{gone: tc.gone, err: tc.describe}
			var logs bytes.Buffer
			r := &Reaper{Analyses: as, Workflows: wf, Worker: reapWorker, Now: func() time.Time { return now }, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			r.Reap(t.Context())
			if len(wf.asked) != tc.wantAsked || len(as.posts) != tc.wantPosted {
				t.Fatalf("asked %d, posted %d, want %d and %d", len(wf.asked), len(as.posts), tc.wantAsked, tc.wantPosted)
			}
			for i, p := range as.posts {
				if p.GetId() != as.records[i].GetId() || p.GetStatus() != v1.Analysis_Failed || p.GetError() != ended ||
					!p.GetRecorded().AsTime().Equal(now) || p.GetAnalysisSpecId() != "analysisspec:1" || as.callers[i] != reapWorker {
					t.Errorf("post %d = %v by %s, want %s Failed now, by the worker", i, p, as.callers[i], as.records[i].GetId())
				}
			}
			if got := strings.Count(logs.String(), `"event":"`+tc.wantEvent+`"`); tc.wantEvent != "" && got != tc.wantAsked {
				t.Errorf("%d %s events, want %d; logs:\n%s", got, tc.wantEvent, tc.wantAsked, logs.String())
			}
			if tc.wantEvent == "" && logs.Len() != 0 {
				t.Errorf("logged %s, want nothing", logs.String())
			}
		})
	}
}

// Run reaps at once, and returns when its context ends.
func TestReaper_Run(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	wf := &workflows{}
	as := &running{records: []*v1.Analysis{{Id: "analysis:1", Recorded: timestamppb.New(time.Unix(0, 0))}}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Reaper{Analyses: as, Workflows: wf, Now: time.Now, Logger: slog.New(slog.DiscardHandler)}).Run(ctx)
	}()
	cancel()
	<-done
	if len(wf.asked) != 1 {
		t.Errorf("asked %v, want the one Analysis at once", wf.asked)
	}
}
