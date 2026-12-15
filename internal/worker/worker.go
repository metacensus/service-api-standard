// Package worker admits the worker the service binds to specs' sessions and
// to the Analyses it starts: its pod's projected Kubernetes service-account
// token, bound to the API's audience and checked with a TokenReview, as
// metacensus/library-api#280's Part B settles it. A verified worker carries
// its kind on the request context, never in a string the caller sends, and
// reaches only the routes Allowed names, for the records a binding of its
// names, as Reach says; every other analysis or run route, and every other
// record, refuses it 403 not_member, and every other route that takes a
// session 401, as the session middleware answers any token it does not hold.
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
	"github.com/metacensus/library-api/go/store"
)

// Allowed are the RPCs a bound worker reaches. A spec's session reaches every
// one; an Analysis's, its own GetAnalysis and UpdateAnalysis, GetAnalysisSpec
// and ListResults and GetResult. UpdateAnalysis is reached for a spec's
// analyses, so go/service answers it not_runner as the contract does any
// caller but an analysis's own worker, and for an Analysis that has left
// Running, so go/service answers it finished.
var Allowed = map[string]bool{
	"GetAnalysis":          true,
	"GetAnalysisSpec":      true,
	"ListResults":          true,
	"GetResult":            true,
	"ListAnalysisMessages": true,
	"ReplyAnalysisMessage": true,
	"UpdateAnalysis":       true,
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
// and the run that revision reads; Finished reaches it after.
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

// Admission admits Identity, verified by Reviewer, on the routes Allowed
// names, for what Scope reaches.
type Admission struct {
	// Identity is the reviewed user the service binds to every spec's
	// session and every Analysis: "system:serviceaccount:<namespace>:<name>".
	Identity string
	// Audience is the API's, the one Reviewer reviews a token for.
	Audience string
	Reviewer Reviewer
	// Users are the members' sessions, which a token resolves against first.
	Users auth.Sessions
	Scope Scope
	// Now reads the clock a token's exp is held to; defaults to time.Now.
	Now func() time.Time
}

type ctxKey struct{}

// admitted is the worker a request carries: its token, so Sessions resolves
// only that one, and its identity.
type admitted struct{ token, identity string }

// Middleware wraps a handler of the analysis or run routes; rpc is the one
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
			if !a.mayBeWorker(token) {
				next.ServeHTTP(w, r) // the session middleware answers 401
				return
			}
			user, err := a.Reviewer.Review(r.Context(), token)
			switch {
			case errors.Is(err, ErrRefused), err == nil && user != a.Identity:
				next.ServeHTTP(w, r) // the session middleware answers 401
				return
			case err != nil:
				server.WriteError(w, unavailable(err))
				return
			}
			reaches, err := a.reaches(r, rpc, user)
			switch {
			case err != nil:
				server.WriteError(w, unavailable(err))
			case !reaches:
				server.WriteError(w, &server.Error{Status: http.StatusForbidden, Code: "not_member", Message: "a worker's binding does not reach this"})
			default:
				ctx := context.WithValue(r.Context(), ctxKey{}, admitted{token: token, identity: user})
				next.ServeHTTP(w, r.WithContext(ctx))
			}
		})
	}
}

// mayBeWorker reads token's claims unverified and reports whether it is
// shaped as the worker's live token for the API's audience. It is a cheap
// filter: a token that is not (a member's expired one, another service
// account's, garbage) costs the cluster's API server no review. A crafted
// token with the right aud, sub and exp still does; the TokenReview stays
// the check.
func (a *Admission) mayBeWorker(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Aud audiences `json:"aud"`
		Sub string    `json:"sub"`
		Exp int64     `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return false
	}
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	return slices.Contains(claims.Aud, a.Audience) && claims.Sub == a.Identity && claims.Exp > now().Unix()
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

// reaches reports whether a binding of the worker identity reaches rpc's
// record.
func (a *Admission) reaches(r *http.Request, rpc, identity string) (bool, error) {
	if !Allowed[rpc] {
		return false, nil
	}
	reach := Reach{Identity: identity, TopicID: r.PathValue("topicId")}
	switch rpc {
	case "GetAnalysis":
		reach.AnalysisID = r.PathValue("analysisId")
	case "UpdateAnalysis":
		reach.AnalysisID, reach.Finished = r.PathValue("analysisId"), true
	case "ListResults", "GetResult":
		reach.RunID = r.PathValue("runId")
	case "GetAnalysisSpec":
		reach.SpecID = r.PathValue("analysisSpecId")
		revision, _ := strconv.ParseUint(r.URL.Query().Get("revision"), 10, 32)
		reach.Revision = uint32(revision)
	default:
		reach.SpecID = r.PathValue("analysisSpecId")
	}
	return a.Scope.Reaches(r.Context(), reach)
}

func unavailable(err error) *server.Error {
	return &server.Error{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "the worker's binding cannot be checked now", Err: err}
}

func admittedFrom(ctx context.Context) (admitted, bool) {
	w, ok := ctx.Value(ctxKey{}).(admitted)
	return w, ok
}

// Sessions resolves a member's token, and else the token of the worker
// Middleware admitted on the request.
type Sessions struct{ auth.Sessions }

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
