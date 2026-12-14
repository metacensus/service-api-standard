// Package worker admits the worker the service binds to analyses' sessions:
// its pod's projected Kubernetes service-account token, bound to the API's
// audience and checked with a TokenReview, as metacensus/library-api#280's
// Part B settles it. A verified worker carries its kind on the request
// context, never in a string the caller sends, and reaches only the routes
// Reads names; every other analysis or run route refuses it 403 not_member,
// and every other route 401, as the session middleware answers any token it
// does not hold.
package worker

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/store"
)

// Reads are the RPCs a worker bound to a spec's session reaches.
// UpdateAnalysis is among them so go/service answers it not_runner, as the
// contract does to any caller but an analysis's own worker.
var Reads = map[string]bool{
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

// Admission admits Identity, verified by Reviewer, on the routes Reads names.
type Admission struct {
	// Identity is the reviewed user the service binds to every spec's
	// session: "system:serviceaccount:<namespace>:<name>".
	Identity string
	Reviewer Reviewer
	// Users are the members' sessions, which a token resolves against first.
	Users auth.Sessions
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
			user, err := a.Reviewer.Review(r.Context(), token)
			switch {
			case errors.Is(err, ErrRefused), err == nil && user != a.Identity:
				next.ServeHTTP(w, r) // the session middleware answers 401
			case err != nil:
				server.WriteError(w, &server.Error{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "the worker's token cannot be checked now", Err: err})
			case !Reads[rpc]:
				server.WriteError(w, &server.Error{Status: http.StatusForbidden, Code: "not_member", Message: "a worker's binding does not reach this route"})
			default:
				ctx := context.WithValue(r.Context(), ctxKey{}, admitted{token: token, identity: user})
				next.ServeHTTP(w, r.WithContext(ctx))
			}
		})
	}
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
