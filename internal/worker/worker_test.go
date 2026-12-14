package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/store"
)

const (
	identity = "system:serviceaccount:staging:stats-agent"
	audience = "service-api-standard"
)

// now is the clock Admission holds a token's exp to.
var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// jwt is a token whose payload carries claims, unsigned: the reviewer stands
// in for the signature's check, and sig tells its tokens apart.
func jwt(claims map[string]any, sig string) string {
	payload, _ := json.Marshal(claims)
	return "h." + base64.RawURLEncoding.EncodeToString(payload) + "." + sig
}

// claims are the worker's projected token's, with over replacing a claim.
func claims(over map[string]any) map[string]any {
	c := map[string]any{"aud": []string{audience}, "sub": identity, "exp": now.Add(time.Hour).Unix()}
	for k, v := range over {
		c[k] = v
	}
	return c
}

// The worker's claims under each signature, and claims the filter skips.
var (
	workerToken = jwt(claims(nil), "worker")
	otherToken  = jwt(claims(nil), "other")
	forged      = jwt(claims(nil), "forged")
	down        = jwt(claims(nil), "down")
	audString   = jwt(claims(map[string]any{"aud": audience}), "worker")
	otherAud    = jwt(claims(map[string]any{"aud": []string{"https://kubernetes.default.svc"}}), "worker")
	otherSub    = jwt(claims(map[string]any{"sub": "system:serviceaccount:staging:other"}), "worker")
	expired     = jwt(claims(map[string]any{"exp": now.Add(-time.Second).Unix()}), "worker")
	noExp       = jwt(claims(map[string]any{"exp": nil}), "worker")
)

// scope reaches spec "opened", analysis "of-opened" and run "read".
type scope struct{}

func (scope) SessionReaches(_ context.Context, topicID, specID, analysisID, runID string) (bool, error) {
	return topicID == "topic-1" && (specID == "opened" || analysisID == "of-opened" || runID == "read"), nil
}

// reviewer authenticates a token signed "worker" as identity and one signed
// "other" as another service account, refuses every other token, fails on
// "down", and counts the reviews it is asked for.
type reviewer struct{ reviews int }

func (r *reviewer) Review(_ context.Context, token string) (string, error) {
	r.reviews++
	switch token[strings.LastIndex(token, ".")+1:] {
	case "worker":
		return identity, nil
	case "other":
		return "system:serviceaccount:staging:other", nil
	case "down":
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
	cases := []struct {
		name    string
		rpc     string
		path    map[string]string
		token   string
		status  int
		code    string
		caller  string // the caller the session middleware resolves
		reviews int    // the TokenReviews it costs
	}{
		{"success - the worker on an opened spec's conversation", "ListAnalysisMessages", spec("opened"), workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker posting its reply", "ReplyAnalysisMessage", spec("opened"), workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker reading an opened spec's analysis", "GetAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "of-opened"}, workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker reading a run an opened spec reads", "GetResult", map[string]string{"topicId": "topic-1", "runId": "read"}, workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker on an opened spec's UpdateAnalysis, for go/service to refuse", "UpdateAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "of-opened"}, workerToken, http.StatusOK, "", identity, 1},
		{"success - a token whose aud is a string", "GetAnalysisSpec", spec("opened"), audString, http.StatusOK, "", identity, 1},
		{"success - a member passes through", "SendAnalysisMessage", spec("opened"), member.Access, http.StatusOK, "", "user-1", 0},
		{"error - the worker on a spec with no session", "ListAnalysisMessages", spec("closed"), workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on another topic", "GetAnalysisSpec", map[string]string{"topicId": "topic-2", "analysisSpecId": "opened"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on a run no opened spec reads", "ListResults", map[string]string{"topicId": "topic-1", "runId": "other"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on a route its binding does not reach", "SendAnalysisMessage", spec("opened"), workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on UpdateAnalysis of a spec with no session", "UpdateAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "other"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on a run write", "CreateResult", map[string]string{"topicId": "topic-1", "runId": "read"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - another service account", "ListAnalysisMessages", spec("opened"), otherToken, http.StatusUnauthorized, "unauthenticated", "", 1},
		{"error - a token the review refuses", "ListAnalysisMessages", spec("opened"), forged, http.StatusUnauthorized, "unauthenticated", "", 1},
		{"error - a token that is no JWT, unreviewed", "ListAnalysisMessages", spec("opened"), "opaque", http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a JWT whose payload is no JSON, unreviewed", "ListAnalysisMessages", spec("opened"), "h.worker.s", http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a token for another audience, unreviewed", "ListAnalysisMessages", spec("opened"), otherAud, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a token for another subject, unreviewed", "ListAnalysisMessages", spec("opened"), otherSub, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - an expired token, unreviewed", "ListAnalysisMessages", spec("opened"), expired, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a token with no exp, unreviewed", "ListAnalysisMessages", spec("opened"), noExp, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - no token", "ListAnalysisMessages", spec("opened"), "", http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - the review cannot be reached", "ListAnalysisMessages", spec("opened"), down, http.StatusServiceUnavailable, "unavailable", "", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rv := &reviewer{}
			a := &Admission{Identity: identity, Audience: audience, Reviewer: rv, Users: users, Scope: scope{}, Now: func() time.Time { return now }}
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
			if rv.reviews != tc.reviews {
				t.Errorf("reviews = %d, want %d", rv.reviews, tc.reviews)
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
