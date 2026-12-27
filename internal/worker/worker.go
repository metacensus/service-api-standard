// Package worker admits the two workers the service binds: the analysis
// agent, bound to specs' sessions and to the Analyses the service starts, and
// the run chat agent, bound to every run's conversations. Each is its pod's
// projected Kubernetes service-account token, bound to the API's audience and
// checked with a TokenReview, as https://github.com/metacensus/library-api/issues/280's Part B settles
// it. A verified worker carries its identity on the request context, never in
// a string the caller sends, and reaches only what its Binding names; every
// other analysis, run or run chat route, and every other record, refuses it
// 403 not_member, and every other route that takes a session 401, as the
// session middleware answers any token it does not hold.
package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/store"
)

// analysisRPCs are the RPCs the analysis agent reaches; Reach says which
// records.
var analysisRPCs = []string{
	"GetAnalysis", "GetAnalysisSpec", "GetRun", "ListResults", "GetResult",
	"ListAnalysisChatMessages", "ReplyAnalysisChatMessage", "UpdateAnalysis",
}

// runChatRPCs are the RPCs the run chat agent reaches, on any run of any
// topic: go/service checks the topic, the run and the member.
var runChatRPCs = []string{
	"GetRun", "ListResults", "GetResult", "ListVocabularies", "ListReviewSets", "ListJudgments",
	"GetApprovedRun", "ListRunChatMessages", "ReplyRunChatMessage",
}

// ErrRefused is a token the reviewer does not authenticate for the audience.
var ErrRefused = errors.New("worker: token refused")

// Reviewer returns the user a token authenticates as, for the API's
// audience; ErrRefused for a token it does not.
type Reviewer interface {
	Review(ctx context.Context, token string) (string, error)
}

// Reach is what a request asks of a worker's bindings: the topic, and one of
// a spec, an analysis or a run.
//
// A spec's session, once opened, reaches the spec at any revision, its
// analyses, and the run any of its revisions reads. An Analysis whose runner
// is Identity reaches, while Running, itself, its spec at its spec_revision,
// and the run that revision reads.
//
// One identity holds both bindings, so once a spec's session has opened, the
// runner of its Analysis also reaches the spec at any revision, its other
// analyses and the runs any revision reads; and a session's worker posts
// UpdateAnalysis on each Running Analysis started under that identity. An
// Analysis it runs is also reached, with Finished, once it has left Running,
// so go/service answers it finished.
type Reach struct {
	Identity, TopicID         string
	SpecID, AnalysisID, RunID string
	// Revision is the spec revision GetAnalysisSpec reads; 0, its latest,
	// which only a session reaches.
	Revision uint32
	// Finished reaches an Analysis that has left Running.
	Finished bool
}

// Scope reports whether a binding of the topic reaches what a request names.
type Scope interface {
	Reaches(ctx context.Context, reach Reach) (bool, error)
}

// Binding admits one identity, verified by Reviewer, on the routes its RPC
// list names, for what Scope reaches.
type Binding struct {
	// Identity is the reviewed user the service binds:
	// "system:serviceaccount:<namespace>:<name>".
	Identity string
	// Audience is the API's, the one Reviewer reviews this identity's token for.
	Audience string
	Reviewer Reviewer
	// Allowed are the RPCs the identity reaches, and no others.
	Allowed map[string]bool
	// Scope says which records an Allowed RPC reaches; required.
	Scope Scope
}

// AnalysisBinding binds the analysis agent, to what scope reaches on the
// analysis agent's RPCs.
func AnalysisBinding(identity, audience string, reviewer Reviewer, scope Scope) Binding {
	return Binding{Identity: identity, Audience: audience, Reviewer: reviewer, Allowed: set(analysisRPCs), Scope: scope}
}

// RunChatBinding binds the run chat agent, to any run of any topic on the run
// chat agent's RPCs.
func RunChatBinding(identity, audience string, reviewer Reviewer) Binding {
	return Binding{Identity: identity, Audience: audience, Reviewer: reviewer, Allowed: set(runChatRPCs), Scope: AnyRun{}}
}

// AnyRun is the Scope that reaches every record its RPC names: the run chat
// agent's, whose topic, run and member go/service checks.
type AnyRun struct{}

func (AnyRun) Reaches(context.Context, Reach) (bool, error) { return true, nil }

func set(rpcs []string) map[string]bool {
	out := make(map[string]bool, len(rpcs))
	for _, rpc := range rpcs {
		out[rpc] = true
	}
	return out
}

// Admission admits the identities of its Bindings, each on its own.
type Admission struct {
	Bindings []Binding
	// Users are the members' sessions, which a token resolves against first.
	Users auth.Sessions
	// Now reads the clock a token's exp is held to; defaults to time.Now.
	Now func() time.Time
	// OnError, when set, hears the error behind each 5xx the middleware
	// answers, as a generated route's runtime would, named by the route's
	// "Service.Method": server.LogFault.
	OnError func(route string, err error)
}

type ctxKey struct{}

// admitted is the worker a request carries: its token, so Sessions resolves
// only that one, and its identity.
type admitted struct{ token, identity string }

// Middleware wraps a handler of the analysis, run or run chat routes; rpc is the one
// it serves. It runs before the session middleware.
func (a *Admission) Middleware(rpc string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			if !strings.EqualFold(scheme, "bearer") || token == "" {
				next.ServeHTTP(w, r)
				return
			}
			if _, err := a.Users.Resolve(r.Context(), token); err == nil {
				next.ServeHTTP(w, r)
				return
			}
			b := a.bindingOf(token)
			if b == nil {
				next.ServeHTTP(w, r) // the session middleware answers 401
				return
			}
			user, err := b.Reviewer.Review(r.Context(), token)
			switch {
			case errors.Is(err, ErrRefused), err == nil && user != b.Identity:
				next.ServeHTTP(w, r) // the session middleware answers 401
				return
			case err != nil:
				a.fail(w, rpc, unavailable(err))
				return
			}
			reaches, err := b.reaches(r, rpc)
			switch {
			case errors.Is(err, errBadRevision):
				server.WriteError(w, &server.Error{Status: http.StatusBadRequest, Code: routes.CodeQueryInvalid, Message: "revision is not a revision number"})
			case err != nil:
				a.fail(w, rpc, unavailable(err))
			case !reaches:
				server.WriteError(w, &server.Error{Status: http.StatusForbidden, Code: routes.CodeNotMember, Message: "a worker's binding does not reach this"})
			default:
				ctx := context.WithValue(r.Context(), ctxKey{}, admitted{token: token, identity: user})
				next.ServeHTTP(w, r.WithContext(ctx))
			}
		})
	}
}

// fail answers e, a 5xx, after handing it to OnError once, as a generated
// route does.
func (a *Admission) fail(w http.ResponseWriter, rpc string, e *server.Error) {
	if a.OnError != nil {
		route := rpc
		for _, r := range routes.Routes {
			if r.RPC == rpc {
				route = r.Service + "." + r.RPC
				break
			}
		}
		a.OnError(route, e)
	}
	server.WriteError(w, e)
}

// bindingOf reads token's claims unverified and returns the Binding whose
// live token for the API's audience it is shaped as, or nil. It is a cheap
// filter: a token that is not (a member's expired one, another service
// account's, garbage) costs the cluster's API server no review. A crafted
// token with the right aud, sub and exp still does; the TokenReview stays
// the check.
func (a *Admission) bindingOf(token string) *Binding {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		Aud audiences `json:"aud"`
		Sub string    `json:"sub"`
		Exp int64     `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	if claims.Exp <= now().Unix() {
		return nil
	}
	for i := range a.Bindings {
		if b := &a.Bindings[i]; claims.Sub == b.Identity && slices.Contains(claims.Aud, b.Audience) {
			return b
		}
	}
	return nil
}

// audiences is a JWT's aud, which is a string or an array of them.
type audiences []string

func (au *audiences) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*au = audiences{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(au))
}

// errBadRevision is a revision query that is not a number.
var errBadRevision = errors.New("worker: malformed revision")

// reaches reports whether the binding reaches rpc's record.
func (b *Binding) reaches(r *http.Request, rpc string) (bool, error) {
	if !b.Allowed[rpc] {
		return false, nil
	}
	if b.Scope == nil {
		return false, nil
	}
	reach := Reach{Identity: b.Identity, TopicID: r.PathValue("topicId")}
	switch rpc {
	case "GetAnalysis":
		reach.AnalysisID = r.PathValue("analysisId")
	case "UpdateAnalysis":
		reach.AnalysisID, reach.Finished = r.PathValue("analysisId"), true
	case "GetRun", "ListResults", "GetResult":
		reach.RunID = r.PathValue("runId")
	case "GetAnalysisSpec":
		reach.SpecID = r.PathValue("analysisSpecId")
		if q := r.URL.Query().Get("revision"); q != "" {
			revision, err := strconv.ParseUint(q, 10, 32)
			if err != nil {
				return false, errBadRevision
			}
			reach.Revision = uint32(revision)
		}
	default:
		reach.SpecID = r.PathValue("analysisSpecId")
	}
	return b.Scope.Reaches(r.Context(), reach)
}

func unavailable(err error) *server.Error {
	return &server.Error{Status: http.StatusServiceUnavailable, Code: routes.CodeUnavailable, Message: "the worker's binding cannot be checked now", Err: err}
}

func admittedFrom(ctx context.Context) (admitted, bool) {
	w, ok := ctx.Value(ctxKey{}).(admitted)
	return w, ok
}

// Sessions resolves a member's token, and else the token of the worker
// Middleware admitted on the request.
type Sessions struct{ auth.Sessions }

// WithWorker is s as Sessions, an auth.AccountSessions still when s is one, so
// a service behind it ends an account's sessions only where s can. RevokeCaller
// ends a member's sessions alone: a worker's token is its binding's, never a
// session.
func WithWorker(s auth.Sessions) auth.Sessions {
	if account, ok := s.(auth.AccountSessions); ok {
		return accountSessions{Sessions{s}, account}
	}
	return Sessions{s}
}

type accountSessions struct {
	Sessions
	account auth.AccountSessions
}

func (s accountSessions) RevokeCaller(ctx context.Context, callerID string) error {
	return s.account.RevokeCaller(ctx, callerID)
}

func (s Sessions) Resolve(ctx context.Context, token string) (string, error) {
	id, err := s.Sessions.Resolve(ctx, token)
	if err == nil {
		return id, nil
	}
	if w, ok := admittedFrom(ctx); ok && w.token == token {
		return w.identity, nil
	}
	return "", err
}

// Members is a store.Store whose GetMember also answers for the worker
// Middleware admitted, so the routes it reaches check it as they check a
// member.
type Members struct{ store.Store }

func (m Members) GetMember(ctx context.Context, topicID, userID string) (*v1.Member, error) {
	if w, ok := admittedFrom(ctx); ok && w.identity == userID {
		if _, err := m.GetTopic(ctx, topicID); err != nil {
			return nil, err
		}
		return &v1.Member{Id: userID}, nil
	}
	return m.Store.GetMember(ctx, topicID, userID)
}
