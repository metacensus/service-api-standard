//go:build integration

package analysis_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/analysis"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

const (
	topicID = "topic-1"
	member  = "user-member"
)

type members struct{ store.Store }

func (members) GetTopic(_ context.Context, id string) (*v1.TopicSigned, error) {
	return &v1.TopicSigned{Id: id}, nil
}

func (members) GetMember(_ context.Context, _, userID string) (*v1.Member, error) {
	return &v1.Member{Id: userID}, nil
}

type agent struct{ err error }

func (a agent) Wake(context.Context, v1.AnalysisSandbox_Kind, *v1.AnalysisChatMessage) error {
	return a.err
}

// TestSendAnalysisChatMessage_SessionState sends one message over Postgres and
// reads the spec's session: a Wake that fails leaves it Failed at the send's
// time, one that succeeds leaves it Reading.
func TestSendAnalysisChatMessage_SessionState(t *testing.T) {
	sentAt := time.Date(2026, 12, 24, 10, 0, 0, 123456789, time.UTC)
	failedAt := sentAt.Add(time.Minute)
	cases := []struct {
		name     string
		wakeErr  error
		want     v1.AnalysisSession_State
		wantTime time.Time
	}{
		{"a woken agent reads", nil, v1.AnalysisSession_Reading, sentAt},
		{"an agent that cannot be woken leaves the session failed", errors.New("temporal down"), v1.AnalysisSession_Failed, failedAt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			analyses := postgres.NewAnalyses(pgtest.Shared(t))
			specID := store.NewID(store.AnalysisSpecID)
			if err := analyses.CreateAnalysisSpec(t.Context(), &v1.AnalysisSpec{
				Id: specID, TopicId: topicID, Revision: 1, Sandbox: v1.AnalysisSandbox_StatsPython,
			}); err != nil {
				t.Fatal(err)
			}
			r := analysis.New(analysis.Config{
				Store:    members{},
				Analyses: analyses,
				Handlers: service.New(service.Config{Store: members{}, Analyses: analyses, Now: func() time.Time { return sentAt }, Sessions: auth.NewMemorySessions(), Challenges: auth.NewMemoryChallenges(auth.ChallengeConfig{})}),
				Agent:    agent{err: tc.wakeErr},
				Now:      func() time.Time { return failedAt },
			})
			_, err := r.SendAnalysisChatMessage(callerCtx(t), &v1.AnalysisChatMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID, Text: "why?"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := analyses.GetAnalysisSession(t.Context(), topicID, specID)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.wantTime
			if got.GetState() != tc.want || !got.GetSince().AsTime().Equal(want) {
				t.Errorf("session = %v since %v, want %v since %v", got.GetState(), got.GetSince().AsTime(), tc.want, want)
			}
		})
	}
}

// callerCtx is a context carrying member, as the session middleware leaves it.
func callerCtx(t *testing.T) context.Context {
	t.Helper()
	s := auth.NewMemorySessions()
	tok, err := s.IssueWithKey(t.Context(), member, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	var ctx context.Context
	auth.Middleware(s)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
		ServeHTTP(nil, &http.Request{Header: http.Header{"Authorization": {"Bearer " + tok.Access}}})
	return ctx
}
