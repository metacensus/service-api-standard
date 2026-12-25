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
	"github.com/metacensus/library-api/go/server"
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
	payload, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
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

// scope holds, in "topic-1", a session that reaches spec "opened", analysis
// "of-opened" and run "read"; and two Analyses whose runner is identity, of
// spec "bound" at revision 2, which reads run "bound-run": "running", and
// "finished", which has left Running.
type scope struct{}

func (scope) Reaches(_ context.Context, r Reach) (bool, error) {
	if r.TopicID != "topic-1" {
		return false, nil
	}
	session := r.SpecID == "opened" || r.AnalysisID == "of-opened" || r.RunID == "read"
	bound := func(id string, running bool) bool {
		return r.Identity == identity && (running || r.Finished && r.AnalysisID == id) &&
			(r.AnalysisID == id || r.SpecID == "bound" && r.Revision == 2 || r.RunID == "bound-run")
	}
	return session || bound("running", true) || bound("finished", false), nil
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

func TestBindings_InTheManifest(t *testing.T) {
	for name, rpcs := range map[string][]string{"the analysis agent": analysisRPCs, "the run chat agent": runChatRPCs} {
		for _, rpc := range rpcs {
			if !slices.ContainsFunc(routes.Routes, func(r routes.Route) bool {
				return r.RPC == rpc && (r.Service == "AnalysisRoutes" || r.Service == "RunRoutes" || r.Service == "RunChatRoutes")
			}) {
				t.Errorf("%s reaches %s, which no analysis, run or run chat route serves", name, rpc)
			}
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
		{"success - the worker on an opened spec's conversation", "ListAnalysisChatMessages", spec("opened"), workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker posting its reply", "ReplyAnalysisChatMessage", spec("opened"), workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker reading an opened spec's analysis", "GetAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "of-opened"}, workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker reading the record of a run an opened spec reads", "GetRun", map[string]string{"topicId": "topic-1", "runId": "read"}, workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker reading a run an opened spec reads", "GetResult", map[string]string{"topicId": "topic-1", "runId": "read"}, workerToken, http.StatusOK, "", identity, 1},
		{"success - the worker on an opened spec's UpdateAnalysis, for go/service to refuse", "UpdateAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "of-opened"}, workerToken, http.StatusOK, "", identity, 1},
		{"success - a token whose aud is a string", "GetAnalysisSpec", spec("opened"), audString, http.StatusOK, "", identity, 1},
		{"success - a member passes through", "SendAnalysisChatMessage", spec("opened"), member.Access, http.StatusOK, "", "user-1", 0},
		{"error - the worker on a spec with no session", "ListAnalysisChatMessages", spec("closed"), workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on another topic", "GetAnalysisSpec", map[string]string{"topicId": "topic-2", "analysisSpecId": "opened"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on a run no opened spec reads", "ListResults", map[string]string{"topicId": "topic-1", "runId": "other"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on the record of a run no opened spec reads", "GetRun", map[string]string{"topicId": "topic-1", "runId": "other"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on a route its binding does not reach", "SendAnalysisChatMessage", spec("opened"), workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on UpdateAnalysis of a spec with no session", "UpdateAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "other"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - the worker on a run write", "CreateResult", map[string]string{"topicId": "topic-1", "runId": "read"}, workerToken, http.StatusForbidden, "not_member", "", 1},
		{"error - another service account", "ListAnalysisChatMessages", spec("opened"), otherToken, http.StatusUnauthorized, "unauthenticated", "", 1},
		{"error - a token the review refuses", "ListAnalysisChatMessages", spec("opened"), forged, http.StatusUnauthorized, "unauthenticated", "", 1},
		{"error - a token that is no JWT, unreviewed", "ListAnalysisChatMessages", spec("opened"), "opaque", http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a JWT whose payload is no JSON, unreviewed", "ListAnalysisChatMessages", spec("opened"), "h.worker.s", http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a token for another audience, unreviewed", "ListAnalysisChatMessages", spec("opened"), otherAud, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a token for another subject, unreviewed", "ListAnalysisChatMessages", spec("opened"), otherSub, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - an expired token, unreviewed", "ListAnalysisChatMessages", spec("opened"), expired, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - a token with no exp, unreviewed", "ListAnalysisChatMessages", spec("opened"), noExp, http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - no token", "ListAnalysisChatMessages", spec("opened"), "", http.StatusUnauthorized, "unauthenticated", "", 0},
		{"error - the review cannot be reached", "ListAnalysisChatMessages", spec("opened"), down, http.StatusServiceUnavailable, "unavailable", "", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rv := &reviewer{}
			a := &Admission{Bindings: []Binding{AnalysisBinding(identity, audience, rv, scope{})}, Users: users, Now: func() time.Time { return now }}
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
			_ = json.Unmarshal(rec.Body.Bytes(), &failure) //nolint:errcheck // a case with no error body leaves Code empty, which the case compares
			if rec.Code != tc.status || failure.Code != tc.code || caller != tc.caller {
				t.Errorf("= %d %q as %q, want %d %q as %q", rec.Code, failure.Code, caller, tc.status, tc.code, tc.caller)
			}
			if rv.reviews != tc.reviews {
				t.Errorf("reviews = %d, want %d", rv.reviews, tc.reviews)
			}
		})
	}
}

func TestAdmission_AnalysisBinding(t *testing.T) {
	analysis := func(id string) map[string]string { return map[string]string{"topicId": "topic-1", "analysisId": id} }
	bound := map[string]string{"topicId": "topic-1", "analysisSpecId": "bound"}
	run := map[string]string{"topicId": "topic-1", "runId": "bound-run"}
	cases := []struct {
		name   string
		rpc    string
		path   map[string]string
		query  string
		status int
	}{
		{"success - its own Analysis", "GetAnalysis", analysis("running"), "", http.StatusOK},
		{"success - its spec at its revision", "GetAnalysisSpec", bound, "?revision=2", http.StatusOK},
		{"success - its revision's run record", "GetRun", run, "", http.StatusOK},
		{"success - its revision's run", "ListResults", run, "", http.StatusOK},
		{"success - a result of its revision's run", "GetResult", run, "", http.StatusOK},
		{"success - its post", "UpdateAnalysis", analysis("running"), "", http.StatusOK},
		{"success - its post once finished, for go/service to refuse", "UpdateAnalysis", analysis("finished"), "", http.StatusOK},
		{"error - its spec at a malformed revision", "GetAnalysisSpec", bound, "?revision=x", http.StatusBadRequest},
		{"error - its spec with an empty revision reads as none, which it does not reach", "GetAnalysisSpec", bound, "?revision=", http.StatusForbidden},
		{"error - its spec at another revision", "GetAnalysisSpec", bound, "?revision=1", http.StatusForbidden},
		{"error - its spec at its latest", "GetAnalysisSpec", bound, "", http.StatusForbidden},
		{"error - its spec's conversation", "ListAnalysisChatMessages", bound, "", http.StatusForbidden},
		{"error - another run", "ListResults", map[string]string{"topicId": "topic-1", "runId": "other"}, "", http.StatusForbidden},
		{"error - another run's record", "GetRun", map[string]string{"topicId": "topic-1", "runId": "other"}, "", http.StatusForbidden},
		{"error - its Analysis once finished", "GetAnalysis", analysis("finished"), "", http.StatusForbidden},
		{"error - its run's write", "CreateResult", run, "", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			users := auth.NewMemorySessions()
			a := &Admission{Bindings: []Binding{AnalysisBinding(identity, audience, &reviewer{}, scope{})}, Users: users, Now: func() time.Time { return now }}
			h := a.Middleware(tc.rpc)(auth.Middleware(Sessions{users})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
			req := httptest.NewRequest(http.MethodGet, "/"+tc.query, nil)
			for k, v := range tc.path {
				req.SetPathValue(k, v)
			}
			req.Header.Set("Authorization", "Bearer "+workerToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Errorf("= %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			if tc.status == http.StatusBadRequest && !strings.Contains(rec.Body.String(), "invalid_argument") {
				t.Errorf("body = %s, want code invalid_argument", rec.Body)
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

func TestWithWorker_KeepsAccountSessions(t *testing.T) {
	tests := []struct {
		name    string
		wrapped auth.Sessions
		account bool
	}{
		{name: "success - over an AccountSessions", wrapped: auth.NewMemorySessions(), account: true},
		{name: "success - over a Sessions alone", wrapped: Sessions{auth.NewMemorySessions()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := WithWorker(tt.wrapped)
			ctx := context.WithValue(t.Context(), ctxKey{}, admitted{token: workerToken, identity: identity})
			if got, err := s.Resolve(ctx, workerToken); err != nil || got != identity {
				t.Errorf("the admitted token = %q, %v, want %q", got, err, identity)
			}
			account, ok := s.(auth.AccountSessions)
			if ok != tt.account {
				t.Fatalf("an auth.AccountSessions = %t, want %t", ok, tt.account)
			}
			if !ok {
				return
			}
			tok, err := tt.wrapped.Issue(t.Context(), "ada")
			if err != nil {
				t.Fatal(err)
			}
			if err := account.RevokeCaller(t.Context(), "ada"); err != nil {
				t.Fatalf("RevokeCaller: %v", err)
			}
			if _, err := s.Resolve(t.Context(), tok.Access); err == nil {
				t.Error("a member's token resolved after RevokeCaller")
			}
		})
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

const (
	chatIdentity = "system:serviceaccount:staging:run-chat-agent"
	chatAudience = "service-api-standard-run-chat"
)

func TestAdmission_TwoBindings(t *testing.T) {
	chatToken := jwt(map[string]any{"aud": []string{chatAudience}, "sub": chatIdentity, "exp": now.Add(time.Hour).Unix()}, "chat")
	// A token minted for the run chat agent's audience under the analysis agent's identity.
	crossed := jwt(map[string]any{"aud": []string{chatAudience}, "sub": identity, "exp": now.Add(time.Hour).Unix()}, "worker")
	run := map[string]string{"topicId": "topic-9", "runId": "run-9"}
	cases := []struct {
		name   string
		rpc    string
		path   map[string]string
		token  string
		status int
		caller string
	}{
		{"success - the run chat agent lists a conversation on any topic's run", "ListRunChatMessages", run, chatToken, http.StatusOK, chatIdentity},
		{"success - the run chat agent replies", "ReplyRunChatMessage", run, chatToken, http.StatusOK, chatIdentity},
		{"success - the run chat agent reads the approved version", "GetApprovedRun", run, chatToken, http.StatusOK, chatIdentity},
		{"success - the run chat agent reads the run", "GetRun", run, chatToken, http.StatusOK, chatIdentity},
		{"success - the analysis agent still replies on its spec", "ReplyAnalysisChatMessage", spec("opened"), workerToken, http.StatusOK, identity},
		{"error - the run chat agent saves the approved version", "UpdateApprovedRun", run, chatToken, http.StatusForbidden, ""},
		{"error - the run chat agent writes a judgment", "CreateJudgment", run, chatToken, http.StatusForbidden, ""},
		{"error - the run chat agent sends as a member", "SendRunChatMessage", run, chatToken, http.StatusForbidden, ""},
		{"error - the run chat agent on an analysis route", "ReplyAnalysisChatMessage", spec("opened"), chatToken, http.StatusForbidden, ""},
		{"error - the run chat agent posting an Analysis", "UpdateAnalysis", map[string]string{"topicId": "topic-1", "analysisId": "of-opened"}, chatToken, http.StatusForbidden, ""},
		{"error - the analysis agent on the run chat reply", "ReplyRunChatMessage", run, workerToken, http.StatusForbidden, ""},
		{"error - the analysis agent on a run chat list", "ListRunChatMessages", run, workerToken, http.StatusForbidden, ""},
		{"error - the analysis agent on the approved version", "GetApprovedRun", run, workerToken, http.StatusForbidden, ""},
		{"error - one identity under the other's audience", "ReplyRunChatMessage", run, crossed, http.StatusUnauthorized, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			users := auth.NewMemorySessions()
			rv := &reviewer{}
			chat := RunChatBinding(chatIdentity, chatAudience, chatReviewer{})
			a := &Admission{Bindings: []Binding{AnalysisBinding(identity, audience, rv, scope{}), chat}, Users: users, Now: func() time.Time { return now }}
			var caller string
			h := a.Middleware(tc.rpc)(auth.Middleware(Sessions{users})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				caller, _ = auth.CallerFrom(r.Context())
			})))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for k, v := range tc.path {
				req.SetPathValue(k, v)
			}
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status || caller != tc.caller {
				t.Errorf("= %d %s as %q, want %d as %q", rec.Code, rec.Body, caller, tc.status, tc.caller)
			}
		})
	}
}

// chatReviewer authenticates a token signed "chat" as the run chat agent.
type chatReviewer struct{}

func (chatReviewer) Review(_ context.Context, token string) (string, error) {
	if strings.HasSuffix(token, ".chat") {
		return chatIdentity, nil
	}
	return "", ErrRefused
}

func TestBinding_NilScopeReachesNothing(t *testing.T) {
	users := auth.NewMemorySessions()
	b := AnalysisBinding(identity, audience, &reviewer{}, nil)
	a := &Admission{Bindings: []Binding{b}, Users: users, Now: func() time.Time { return now }}
	h := a.Middleware("GetAnalysisSpec")(auth.Middleware(Sessions{users})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for k, v := range spec("opened") {
		req.SetPathValue(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+workerToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a binding with no scope = %d, want 403", rec.Code)
	}
}

// failScope cannot say what a worker reaches.
type failScope struct{}

func (failScope) Reaches(context.Context, Reach) (bool, error) {
	return false, errors.New("db down")
}

// A 503 the middleware answers is handed to OnError once, named by its route;
// a 4xx is not.
func TestAdmission_HearsEach503Once(t *testing.T) {
	users := auth.NewMemorySessions()
	cases := []struct {
		name      string
		scope     Scope
		token     string
		status    int
		wantRoute string
	}{
		{"error - the review cannot be reached is a 503, heard once", scope{}, down, http.StatusServiceUnavailable, "AnalysisRoutes.ListAnalysisChatMessages"},
		{"error - a scope that cannot be read is a 503, heard once", failScope{}, workerToken, http.StatusServiceUnavailable, "AnalysisRoutes.ListAnalysisChatMessages"},
		{"error - a worker the binding does not reach is a 403, not heard", scope{}, workerToken, http.StatusForbidden, ""},
		{"error - a token the review refuses is a 401, not heard", scope{}, forged, http.StatusUnauthorized, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var heard []string
			var errs []error
			a := &Admission{
				Bindings: []Binding{AnalysisBinding(identity, audience, &reviewer{}, tc.scope)},
				Users:    users,
				Now:      func() time.Time { return now },
				OnError:  func(route string, err error) { heard, errs = append(heard, route), append(errs, err) },
			}
			h := a.Middleware("ListAnalysisChatMessages")(auth.Middleware(Sessions{users})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
			path := spec("opened")
			if tc.status == http.StatusForbidden {
				path = spec("closed")
			}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for k, v := range path {
				req.SetPathValue(k, v)
			}
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if tc.wantRoute == "" {
				if len(heard) != 0 {
					t.Fatalf("OnError heard %v, want nothing", heard)
				}
				return
			}
			var e *server.Error
			if len(heard) != 1 || heard[0] != tc.wantRoute || !errors.As(errs[0], &e) || e.Status != http.StatusServiceUnavailable {
				t.Errorf("OnError heard %v %v, want one call for %s with a 503", heard, errs, tc.wantRoute)
			}
		})
	}
}
