package analysis

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/metacensus/library-api/go/auth"
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
)

// Served are the RPCs Routes serves in place of go/service's.
var Served = []string{"SendAnalysisMessage", "ReplyAnalysisMessage", "ListAnalysisMessages", "UpdateAnalysisSpec", "CreateAnalysis"}

// served are Served's routes, by "METHOD pattern"; a name the manifest does
// not hold is a panic, so a renamed RPC fails the build's tests.
var served = func() map[string]bool {
	out := map[string]bool{}
	for _, r := range routes.Routes {
		if r.Service == "AnalysisRoutes" && slices.Contains(Served, r.RPC) {
			out[r.Method+" "+r.Prefix+r.Path] = true
		}
	}
	if len(out) != len(Served) {
		panic(fmt.Sprintf("analysis: the route manifest lacks one of %v", Served))
	}
	return out
}()

// admitted are the analysis and run routes, by "METHOD pattern", each to its
// RPC: the routes Mount.Admit wraps.
var admitted = func() map[string]string {
	out := map[string]string{}
	for _, r := range routes.Routes {
		if r.Service == "AnalysisRoutes" || r.Service == "RunRoutes" {
			out[r.Method+" "+r.Prefix+r.Path] = r.RPC
		}
	}
	return out
}()

// Mount registers go/service's handlers with Routes in place of Served, each
// behind the same session middleware. Sessions must be the one Handlers was
// built with.
type Mount struct {
	Handlers *service.Handlers
	Routes   *Routes
	Sessions auth.Sessions
	// Admit, when set, wraps each analysis and run route, outside the
	// session middleware, given the route's RPC: worker.Admission.Middleware.
	Admit func(rpc string) func(http.Handler) http.Handler
}

func (m Mount) Register(mux apiserver.Mux, rt *apiserver.Runtime) {
	m.Handlers.Register(only{inner: mux, served: false, admit: m.Admit}, rt)
	apiserver.RegisterAnalysisRoutes(only{inner: mux, served: true, mw: auth.Middleware(m.Sessions), admit: m.Admit}, rt, m.Routes)
}

// only forwards the routes that are, or are not, served, each behind mw when
// it is set, and an analysis or run route behind admit outside it.
type only struct {
	inner  apiserver.Mux
	served bool
	mw     func(http.Handler) http.Handler
	admit  func(rpc string) func(http.Handler) http.Handler
}

func (o only) Method(method, pattern string, handler http.Handler) {
	key := method + " " + pattern
	if served[key] != o.served {
		return
	}
	if o.mw != nil {
		handler = o.mw(handler)
	}
	if rpc, ok := admitted[key]; ok && o.admit != nil {
		handler = o.admit(rpc)(handler)
	}
	o.inner.Method(method, pattern, handler)
}
