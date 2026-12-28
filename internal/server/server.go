// Package server is the HTTP shell around the API.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/klauspost/compress/gzhttp"
	"github.com/metacensus/library-api/go/kit"
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
)

const shutdownGrace = 10 * time.Second

// Registrar mounts the API's routes; *service.Handlers is one.
type Registrar interface {
	Register(mux apiserver.Mux, rt *apiserver.Runtime)
}

type Server struct {
	port   int
	api    Registrar
	logger *slog.Logger
	checks []kit.Check
}

// New serves api on port, logging through logger; checks are what /readyz
// waits on.
func New(port int, api Registrar, logger *slog.Logger, checks ...kit.Check) *Server {
	return &Server{port: port, api: api, logger: logger, checks: checks}
}

// Handler serves the API under routes.Prefix, behind kit.Handler's request
// id, access log and recovery, and compression.
//
// A JSON response is compressed, zstd or gzip, when the client accepts it: a
// run's Result, Vocabulary or ReviewSet is megabytes of JSON, and its time on
// the wire, not its read, is most of what a reader waits for. Small bodies and
// every other type, a publication's PDF among them, go out as written. The log
// counts the bytes sent.
//
// /healthz and /readyz sit outside the prefix. /healthz touches nothing, so a
// database outage cannot fail the process's liveness; /readyz runs the checks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	live, ready := kit.Health(s.checks...)
	mux.Handle("GET /healthz", live)
	mux.Handle("GET /readyz", ready)
	// Each route mounts once: the run writes that carry a paper's records over
	// a runtime admitting RunBodyBytes, every other over the defaults. PathValue
	// is named because the filter hides the StdMux. kit.WriteError logs the
	// error behind each 5xx, so the runtime sets no OnError.
	std := apiserver.StdMux{ServeMux: mux}
	s.api.Register(only{std, false}, &apiserver.Runtime{Prefix: routes.Prefix, PathValue: apiserver.StdPathValue})
	s.api.Register(only{std, true}, &apiserver.Runtime{Prefix: routes.Prefix, MaxBodyBytes: RunBodyBytes, PathValue: apiserver.StdPathValue})

	return kit.Handler(s.logger, compressJSON(mux))
}

// compressJSON is Handler's compression; its options are constants, so an
// error is a panic that fails the build's tests.
var compressJSON = func() func(http.Handler) http.HandlerFunc {
	wrap, err := gzhttp.NewWrapper(gzhttp.ContentTypes([]string{"application/json"}))
	if err != nil {
		panic(fmt.Sprintf("server: gzhttp: %v", err))
	}
	return wrap
}()

// RunBodyBytes caps the body of a run write that carries a paper's records: a
// Result, Vocabulary or ReviewSet of a real extraction run runs to megabytes.
const RunBodyBytes = 8 << 20

// WideBodies are the RPCs RunBodyBytes admits.
var WideBodies = []string{"CreateResult", "CreateVocabulary", "CreateReviewSet"}

// widePatterns are WideBodies' routes, by "METHOD pattern"; a name the
// manifest does not hold is a panic, so a renamed RPC fails the build's tests.
var widePatterns = func() map[string]bool {
	wide := map[string]bool{}
	for _, r := range routes.Routes {
		if r.Body != "" && slices.Contains(WideBodies, r.RPC) {
			wide[r.Method+" "+r.Prefix+r.Path] = true
		}
	}
	if len(wide) != len(WideBodies) {
		panic(fmt.Sprintf("server: the route manifest lacks one of %v", WideBodies))
	}
	return wide
}()

// only forwards the routes that are, or are not, widePatterns.
type only struct {
	inner apiserver.Mux
	wide  bool
}

func (m only) Method(method, pattern string, handler http.Handler) {
	if widePatterns[method+" "+pattern] == m.wide {
		m.inner.Method(method, pattern, handler)
	}
}

// Run serves until ctx is cancelled, then drains in-flight requests before
// returning.
func (s *Server) Run(ctx context.Context) error {
	addr := net.JoinHostPort("", strconv.Itoa(s.port))
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	s.logger.InfoContext(ctx, "listening",
		slog.String("event", "listening"),
		slog.Int("port", s.port),
		slog.String("prefix", routes.Prefix),
	)

	serveErr := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	s.logger.InfoContext(ctx, "shutting down",
		slog.String("event", "shutting_down"),
		slog.Duration("grace", shutdownGrace))

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		// Grace lapsed with requests still running.
		_ = httpServer.Close()
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return <-serveErr
}
