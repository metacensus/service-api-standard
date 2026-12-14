package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

const identity = "system:serviceaccount:staging:stats-agent"

// reviewer authenticates "worker-token" as identity and "other-token" as
// another service account, refuses every other token, and fails on "down".
type reviewer struct{}

func (reviewer) Review(_ context.Context, token string) (string, error) {
	switch token {
	case "worker-token":
		return identity, nil
	case "other-token":
		return "system:serviceaccount:staging:other", nil
	case "down":
		return "", errors.New("connection refused")
	}
	return "", ErrRefused
}

func TestAdmission_Middleware(t *testing.T) {
	users := auth.NewMemorySessions()
	member, err := users.Issue(t.Context(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	a := &Admission{Identity: identity, Reviewer: reviewer{}, Users: users}
	cases := []struct {
		name   string
		rpc    string
		token  string
		status int
		code   string
		caller string // the caller the session middleware resolves
	}{
		{"success - the worker on a route its binding reaches", "ListAnalysisMessages", "worker-token", http.StatusOK, "", identity},
		{"success - the worker posting its reply", "ReplyAnalysisMessage", "worker-token", http.StatusOK, "", identity},
		{"success - a member passes through", "SendAnalysisMessage", member.Access, http.StatusOK, "", "user-1"},
		{"error - the worker on a route its binding does not reach", "SendAnalysisMessage", "worker-token", http.StatusForbidden, "not_member", ""},
		{"error - the worker on a run write", "CreateResult", "worker-token", http.StatusForbidden, "not_member", ""},
		{"error - another service account", "ListAnalysisMessages", "other-token", http.StatusUnauthorized, "unauthenticated", ""},
		{"error - a token the review refuses", "ListAnalysisMessages", "forged", http.StatusUnauthorized, "unauthenticated", ""},
		{"error - no token", "ListAnalysisMessages", "", http.StatusUnauthorized, "unauthenticated", ""},
		{"error - the review cannot be reached", "ListAnalysisMessages", "down", http.StatusServiceUnavailable, "unavailable", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var caller string
			h := a.Middleware(tc.rpc)(auth.Middleware(Sessions{users})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				caller, _ = auth.CallerFrom(r.Context())
			})))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			var failure struct{ Code string }
			_ = json.Unmarshal(rec.Body.Bytes(), &failure)
			if rec.Code != tc.status || failure.Code != tc.code || caller != tc.caller {
				t.Errorf("= %d %q as %q, want %d %q as %q", rec.Code, failure.Code, caller, tc.status, tc.code, tc.caller)
			}
		})
	}
}

func TestSessions_ResolvesOnlyTheAdmittedToken(t *testing.T) {
	s := Sessions{auth.NewMemorySessions()}
	ctx := context.WithValue(t.Context(), ctxKey{}, admitted{token: "worker-token", identity: identity})
	if got, err := s.Resolve(ctx, "worker-token"); err != nil || got != identity {
		t.Errorf("the admitted token = %q, %v, want %q", got, err, identity)
	}
	if _, err := s.Resolve(ctx, "another"); err == nil {
		t.Error("a token other than the admitted one resolved")
	}
	if _, err := s.Resolve(t.Context(), "worker-token"); err == nil {
		t.Error("the worker's token resolved on a request Middleware did not admit")
	}
}

// topics holds one topic, and no member.
type topics struct{ store.Store }

func (topics) GetTopic(_ context.Context, id string) (*v1.TopicSigned, error) {
	if id != "topic-1" {
		return nil, store.NotFound
	}
	return &v1.TopicSigned{Id: id}, nil
}

func (topics) GetMember(context.Context, string, string) (*v1.Member, error) {
	return nil, store.NotFound
}

func TestMembers_GetMember(t *testing.T) {
	m := Members{topics{}}
	admittedCtx := context.WithValue(t.Context(), ctxKey{}, admitted{token: "worker-token", identity: identity})
	cases := []struct {
		name    string
		ctx     context.Context
		topicID string
		userID  string
		want    store.Kind
	}{
		{"success - the admitted worker", admittedCtx, "topic-1", identity, ""},
		{"error - the admitted worker on an unknown topic", admittedCtx, "topic-2", identity, store.NotFound},
		{"error - the worker's identity, not admitted", t.Context(), "topic-1", identity, store.NotFound},
		{"error - another caller on an admitted request", admittedCtx, "topic-1", "user-1", store.NotFound},
	}
	for _, tc := range cases {
		got, err := m.GetMember(tc.ctx, tc.topicID, tc.userID)
		if store.KindOf(err) != tc.want || (tc.want == "" && got.GetId() != identity) {
			t.Errorf("%s: GetMember = %v, %v, want %q", tc.name, got, err, tc.want)
		}
	}
}
