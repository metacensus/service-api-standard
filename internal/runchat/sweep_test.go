package runchat

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// unanswered holds messages as Postgres does, and records each query.
type unanswered struct {
	records []*v1.RunChatMessage
	err     error
	queries []query
}

type query struct {
	from, to time.Time
	after    *v1.RunChatMessage
	limit    int
}

func (u *unanswered) ListUnansweredRunChatMessages(_ context.Context, from, to time.Time, after *v1.RunChatMessage, limit int) ([]*v1.RunChatMessage, error) {
	u.queries = append(u.queries, query{from, to, after, limit})
	if u.err != nil {
		return nil, u.err
	}
	start := 0
	if after != nil {
		for i, r := range u.records {
			if r == after {
				start = i + 1
			}
		}
	}
	return u.records[start:min(start+limit, len(u.records))], nil
}

func messages(n int) []*v1.RunChatMessage {
	out := make([]*v1.RunChatMessage, n)
	for i := range out {
		out[i] = &v1.RunChatMessage{TopicId: topicID, RunId: runID, UserId: member, Seq: uint32(i + 1)}
	}
	return out
}

func TestSweeper_sweep(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		records     int
		listErr     error
		wakeErr     error
		wantWoke    int
		wantQueries int
		wantLog     string
	}{
		{name: "success - none unanswered", wantQueries: 1},
		{name: "success - each unanswered message is woken", records: 2, wantWoke: 2, wantQueries: 1},
		{name: "success - a full page is followed by the next", records: sweepPage + 1, wantWoke: sweepPage + 1, wantQueries: 2},
		{name: "error - the list fails, and the next sweep tries again", records: 2, listErr: errors.New("db down"), wantQueries: 1, wantLog: "run_chat_sweep_unlisted"},
		{name: "error - a failed wake is logged and the sweep goes on", records: 2, wakeErr: errors.New("temporal down"), wantWoke: 2, wantQueries: 1, wantLog: "run_chat_agent_unwoken"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			u := &unanswered{records: messages(tt.records), err: tt.listErr}
			ag := &agent{err: tt.wakeErr}
			s := &Sweeper{Messages: u, Agent: ag, Now: func() time.Time { return now }, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			s.sweep(t.Context())
			if len(ag.woke) != tt.wantWoke || len(u.queries) != tt.wantQueries {
				t.Fatalf("woke %d over %d queries, want %d over %d", len(ag.woke), len(u.queries), tt.wantWoke, tt.wantQueries)
			}
			for _, q := range u.queries {
				if !q.from.Equal(now.Add(-30*time.Minute)) || !q.to.Equal(now.Add(-2*time.Minute)) || q.limit != sweepPage {
					t.Errorf("query = %+v, want the window 30 to 2 minutes ago, paged by %d", q, sweepPage)
				}
			}
			if tt.wantLog == "" && logs.Len() > 0 || !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log = %q, want event %q", logs.String(), tt.wantLog)
			}
		})
	}
}
