package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/store"
)

const identity = "system:serviceaccount:staging:stats-agent"

// Projected tokens are JWTs: three dot-separated segments.
const (
	workerToken = "h.worker.s"
	otherToken  = "h.other.s"
	forged      = "h.forged.s"
	down        = "h.down.s"
)

// scope reaches spec "opened", analysis "of-opened" and run "read".
type scope struct{}

func (scope) SessionReaches(_ context.Context, topicID, specID, analysisID, runID string) (bool, error) {
	return topicID == "topic-1" && (specID == "opened" || analysisID == "of-opened" || runID == "read"), nil
}

// reviewer authenticates workerToken as identity and otherToken as
// another service account, refuses every other token, and fails on "down".
type reviewer struct{}

func (reviewer) Review(_ context.Context, token string) (string, error) {
	switch token {
	case workerToken:
		return identity, nil
	case otherToken:
		return "system:serviceaccount:staging:other", nil
	case down:
		return "", errors.New("connection refused")
	}
	return "", ErrRefused
}

func spec(id string) map[string]string {
	return map[string]string{"topicId": "topic-1", "analysisSpecId": id}
}

func TestAllowed_InTheManifest(t *testing.T) {
	for rpc := range Allowed {
		if !slices.ContainsFunc(routes.Routes, func(r routes.Route) bool {
			return r.RPC == rpc && (r.Service == "AnalysisRoutes" || r.Service == "RunRoutes")
		}) {
			t.Errorf("Allowed names %s, which no analysis or run route serves", rpc)
		}
	}
}

func TestAdmission_Middleware(t *testing.T) {
	users := auth.NewMemorySessions()
	member, err := users.Issue(t.Context(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	a := &Admission{Identity: identity, Reviewer: reviewer{}, Users: users, Scope: scope{}}
	cases := []struct {
		name   string
		rpc    string
		path   map[string]string
		token  string
		status int
		code   string
		caller string // the caller the session middleware resolves
	}{
		{"success - the worker on an opened spec's conversation", "ListAnalysisMessages", spec("opened"), workerToken, http.StatusOK, "", identity},
		{"success - the worker posting its reply", "ReplyAnalysisMessage", spec("opened"), workerToken, http.StatusOK, "", identity},
		{"success - the worker reading an opened spec's analysis", "GetAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "of-opened"}, workerToken, http.StatusOK, "", identity},
		{"success - the worker reading a run an opened spec reads", "GetResult", map[string]string{"topicId": "topic-1", "runId": "read"}, workerToken, http.StatusOK, "", identity},
		{"success - the worker on UpdateAnalysis, for go/service to refuse", "UpdateAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "any"}, workerToken, http.StatusOK, "", identity},
		{"success - a member passes through", "SendAnalysisMessage", spec("opened"), member.Access, http.StatusOK, "", "user-1"},
		{"error - the worker on a spec with no session", "ListAnalysisMessages", spec("closed"), workerToken, http.StatusForbidden, "not_member", ""},
		{"error - the worker on another topic", "GetAnalysisSpec", map[string]string{"topicId": "topic-2", "analysisSpecId": "opened"}, workerToken, http.StatusForbidden, "not_member", ""},
		{"error - the worker on a run no opened spec reads", "ListResults", map[string]string{"topicId": "topic-1", "runId": "other"}, workerToken, http.StatusForbidden, "not_member", ""},
		{"error - the worker on a route its binding does not reach", "SendAnalysisMessage", spec("opened"), workerToken, http.StatusForbidden, "not_member", ""},
		{"error - the worker on a run write", "CreateResult", map[string]string{"topicId": "topic-1", "runId": "read"}, workerToken, http.StatusForbidden, "not_member", ""},
		{"error - another service account", "ListAnalysisMessages", spec("opened"), otherToken, http.StatusUnauthorized, "unauthenticated", ""},
		{"error - a token the review refuses", "ListAnalysisMessages", spec("opened"), forged, http.StatusUnauthorized, "unauthenticated", ""},
		{"error - a token that is no JWT, unreviewed", "ListAnalysisMessages", spec("opened"), "opaque", http.StatusUnauthorized, "unauthenticated", ""},
		{"error - no token", "ListAnalysisMessages", spec("opened"), "", http.StatusUnauthorized, "unauthenticated", ""},
		{"error - the review cannot be reached", "ListAnalysisMessages", spec("opened"), down, http.StatusServiceUnavailable, "unavailable", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var caller string
			h := a.Middleware(tc.rpc)(auth.Middleware(Sessions{users})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				caller, _ = auth.CallerFrom(r.Context())
			})))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for k, v := range tc.path {
				req.SetPathValue(k, v)
			}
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
	ctx := context.WithValue(t.Context(), ctxKey{}, admitted{token: workerToken, identity: identity})
	if got, err := s.Resolve(ctx, workerToken); err != nil || got != identity {
		t.Errorf("the admitted token = %q, %v, want %q", got, err, identity)
	}
	if _, err := s.Resolve(ctx, "another"); err == nil {
		t.Error("a token other than the admitted one resolved")
	}
	if _, err := s.Resolve(t.Context(), workerToken); err == nil {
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
	admittedCtx := context.WithValue(t.Context(), ctxKey{}, admitted{token: workerToken, identity: identity})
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
