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
	// runners holds each record's runner other than reapWorker.
	runners   map[string]string
	runnerErr error
	listErr   error
	postErr   error
	posts     []*v1.Analysis
	callers   []string
}

func (r *running) ListRunningAnalyses(_ context.Context, cutoff time.Time, afterID string, limit int) ([]*v1.Analysis, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	var out []*v1.Analysis
	for _, a := range r.records {
		if a.GetRecorded().AsTime().Before(cutoff) && a.GetId() > afterID {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b *v1.Analysis) int { return strings.Compare(a.GetId(), b.GetId()) })
	return out[:min(limit, len(out))], nil
}

func (r *running) AnalysisRunner(_ context.Context, _, analysisID string) (string, error) {
	if r.runnerErr != nil {
		return "", r.runnerErr
	}
	if runner, ok := r.runners[analysisID]; ok {
		return runner, nil
	}
	return reapWorker, nil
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

func TestReaper_reap(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		// n Analyses, each recorded age ago.
		n        int
		age      time.Duration
		gone     bool
		list     error
		describe error
		post     error
		// runner is the first Analysis's runner, when not reapWorker.
		runner     string
		runnerErr  error
		wantAsked  int
		wantPosted int
		wantEvent  string
	}{
		{"success - a gone workflow's Analysis is posted Failed", 1, reapGrace + time.Second, true, nil, nil, nil, "", nil, 1, 1, "analysis_reaped"},
		{"success - every page is read", reapPage + 1, time.Hour, true, nil, nil, nil, "", nil, reapPage + 1, reapPage + 1, "analysis_reaped"},
		{"success - a running workflow's Analysis is left Running", 1, time.Hour, false, nil, nil, nil, "", nil, 1, 0, ""},
		{"success - an Analysis within the grace is not asked after", 1, reapGrace - time.Second, true, nil, nil, nil, "", nil, 0, 0, ""},
		{"success - the worker posted first", 1, time.Hour, true, nil, nil, store.Finished, "", nil, 1, 0, ""},
		{"error - the running Analyses are not listed", 1, time.Hour, true, errUnavailable, nil, nil, "", nil, 0, 0, "analysis_reap_unlisted"},
		{"error - the workflow is not described", 1, time.Hour, false, nil, errUnavailable, nil, "", nil, 1, 0, "analysis_reap_undescribed"},
		{"success - an Analysis started under an earlier identity is posted Failed as its runner", 1, time.Hour, true, nil, nil, nil, "system:serviceaccount:staging:earlier", nil, 1, 1, "analysis_reaped"},
		{"error - the runner is not read", 1, time.Hour, true, nil, nil, nil, "", errUnavailable, 1, 0, "analysis_reap_unposted"},
		{"error - the post fails", 1, time.Hour, true, nil, nil, errUnavailable, "", nil, 1, 0, "analysis_reap_unposted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := &running{listErr: tc.list, postErr: tc.post, runnerErr: tc.runnerErr, runners: map[string]string{}}
			if tc.runner != "" {
				as.runners["analysis:000"] = tc.runner
			}
			for i := range tc.n {
				as.records = append(as.records, &v1.Analysis{Id: fmt.Sprintf("analysis:%03d", i), TopicId: "topc:1", AnalysisSpecId: "analysisspec:1",
					Recorded: timestamppb.New(now.Add(-tc.age)), Status: v1.Analysis_Running})
			}
			wf := &workflows{gone: tc.gone, err: tc.describe}
			var logs bytes.Buffer
			r := &Reaper{Analyses: as, Workflows: wf, Now: func() time.Time { return now }, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			r.reap(t.Context())
			if len(wf.asked) != tc.wantAsked || len(as.posts) != tc.wantPosted {
				t.Fatalf("asked %d, posted %d, want %d and %d", len(wf.asked), len(as.posts), tc.wantAsked, tc.wantPosted)
			}
			for i, p := range as.posts {
				if p.GetId() != as.records[i].GetId() || p.GetStatus() != v1.Analysis_Failed || p.GetError() != ended ||
					!p.GetRecorded().AsTime().Equal(now) || p.GetAnalysisSpecId() != "analysisspec:1" || as.callers[i] != wantRunner(as, p.GetId()) {
					t.Errorf("post %d = %v by %s, want %s Failed now, by its runner", i, p, as.callers[i], as.records[i].GetId())
				}
			}
			// One event for each Analysis asked after, or one for the list.
			if got, want := strings.Count(logs.String(), `"event":"`+tc.wantEvent+`"`), max(tc.wantAsked, 1); tc.wantEvent != "" && got != want {
				t.Errorf("%d %s events, want %d; logs:\n%s", got, tc.wantEvent, want, logs.String())
			}
			if tc.wantEvent == "" && logs.Len() != 0 {
				t.Errorf("logged %s, want nothing", logs.String())
			}
		})
	}
}

func wantRunner(as *running, analysisID string) string {
	if runner, ok := as.runners[analysisID]; ok {
		return runner
	}
	return reapWorker
}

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
