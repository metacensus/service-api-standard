package analysis

import (
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/metacensus/library-api/go/auth"
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
)

// Served are the AnalysisRoutes RPCs Routes serves in place of go/service's.
var Served = []string{"SendAnalysisChatMessage", "CreateAnalysis"}

// ServedRunChat are the RunChatRoutes RPCs Mount.RunChat serves in place of
// go/service's.
var ServedRunChat = []string{"SendRunChatMessage"}

// servedAnalysis and servedRunChat are those routes, by "METHOD pattern"; a
// name the manifest does not hold is a panic, so a renamed RPC fails the
// build's tests.
var servedAnalysis, servedRunChat = routeSet("AnalysisRoutes", Served), routeSet("RunChatRoutes", ServedRunChat)

func routeSet(service string, rpcs []string) map[string]bool {
	out := map[string]bool{}
	for _, r := range routes.Routes {
		if r.Service == service && slices.Contains(rpcs, r.RPC) {
			out[r.Method+" "+r.Prefix+r.Path] = true
		}
	}
	if len(out) != len(rpcs) {
		panic(fmt.Sprintf("analysis: the route manifest lacks one of %v", rpcs))
	}
	return out
}

// admitted are the analysis, run and run chat routes, by "METHOD pattern", each to its
// RPC: the routes Mount.Admit wraps.
var admitted = func() map[string]string {
	out := map[string]string{}
	for _, r := range routes.Routes {
		if r.Service == "AnalysisRoutes" || r.Service == "RunRoutes" || r.Service == "RunChatRoutes" {
			out[r.Method+" "+r.Prefix+r.Path] = r.RPC
		}
	}
	return out
}()

// Mount registers go/service's handlers with Routes in place of Served, and
// RunChat, when set, in place of ServedRunChat, each behind the same session
// middleware. Sessions must be the one Handlers was built with.
type Mount struct {
	Handlers *service.Handlers
	Routes   *Routes
	// RunChat serves ServedRunChat; nil leaves them to go/service.
	RunChat  apiserver.RunChatRoutes
	Sessions auth.Sessions
	// Admit, when set, wraps each analysis, run and run chat route, outside the
	// session middleware, given the route's RPC: worker.Admission.Middleware.
	Admit func(rpc string) func(http.Handler) http.Handler
}

func (m Mount) Register(mux apiserver.Mux, rt *apiserver.Runtime) {
	mw := auth.Middleware(m.Sessions)
	replaced := maps.Clone(servedAnalysis)
	if m.RunChat != nil {
		maps.Copy(replaced, servedRunChat)
	}
	m.Handlers.Register(only{inner: mux, set: replaced, served: false, admit: m.Admit}, rt)
	apiserver.RegisterAnalysisRoutes(only{inner: mux, set: servedAnalysis, served: true, mw: mw, admit: m.Admit}, rt, m.Routes)
	if m.RunChat != nil {
		apiserver.RegisterRunChatRoutes(only{inner: mux, set: servedRunChat, served: true, mw: mw, admit: m.Admit}, rt, m.RunChat)
	}
}

// only forwards the routes that are, or are not, in set, each behind mw when
// it is set, and an analysis, run or run chat route behind admit outside it.
type only struct {
	inner  apiserver.Mux
	set    map[string]bool
	served bool
	mw     func(http.Handler) http.Handler
	admit  func(rpc string) func(http.Handler) http.Handler
}

func (o only) Method(method, pattern string, handler http.Handler) {
	key := method + " " + pattern
	if o.set[key] != o.served {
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
