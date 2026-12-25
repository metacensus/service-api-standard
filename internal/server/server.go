// Package server is the HTTP shell around the API.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"time"

	"github.com/klauspost/compress/gzhttp"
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
}

func New(port int, api Registrar, logger *slog.Logger) *Server {
	return &Server{port: port, api: api, logger: logger}
}

// Handler serves the API under routes.Prefix, behind logging, compression and
// recovery.
//
// A JSON response is compressed, zstd or gzip, when the client accepts it: a
// run's Result, Vocabulary or ReviewSet is megabytes of JSON, and its time on
// the wire, not its read, is most of what a reader waits for. Small bodies and
// every other type, a publication's PDF among them, go out as written. The log
// counts the bytes sent.
//
// /healthz sits outside the prefix and touches nothing, so a database outage
// cannot fail the process's liveness.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	// Each route mounts once: the run writes that carry a paper's records over
	// a runtime admitting RunBodyBytes, every other over the defaults. PathValue
	// is named because the filter hides the StdMux.
	std := apiserver.StdMux{ServeMux: mux}
	s.api.Register(only{std, false}, &apiserver.Runtime{Prefix: routes.Prefix, PathValue: apiserver.StdPathValue, OnError: LogFault(s.logger)})
	s.api.Register(only{std, true}, &apiserver.Runtime{Prefix: routes.Prefix, MaxBodyBytes: RunBodyBytes, PathValue: apiserver.StdPathValue, OnError: LogFault(s.logger)})

	return s.requestLogger(compressJSON(s.recoverPanic(mux)))
}

// LogFault is the OnError that logs the error behind each 5xx an API route
// answers: the route, the status the client sees, the code and the error,
// never the request, so no body, path or secret reaches the log. An error that
// is not an *apiserver.Error answers 500; a status below 500 logs nothing.
func LogFault(logger *slog.Logger) func(route string, err error) {
	return func(route string, err error) {
		status := http.StatusInternalServerError
		code := "internal"
		var e *apiserver.Error
		if errors.As(err, &e) && e != nil {
			code = string(e.Code)
			if e.Status >= 100 && e.Status <= 599 {
				status = e.Status
			}
		}
		if status < http.StatusInternalServerError {
			return
		}
		logger.Error("the request failed with a server error",
			slog.String("event", "request_failed"),
			slog.String("route", route),
			slog.Int("status", status),
			slog.String("code", code),
			slog.String("error", err.Error()))
	}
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

// statusRecorder remembers the status and size a handler wrote, for the log.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			s.logger.Info("request completed",
				slog.String("event", "request_completed"),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int("bytes", rec.bytes),
				slog.Duration("elapsed", time.Since(started)),
			)
		}()
		next.ServeHTTP(rec, r)
	})
}

func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			s.logger.Error("request panicked",
				slog.String("event", "request_panicked"),
				slog.Any("panic", recovered),
				slog.String("stack", string(debug.Stack())),
			)
			http.Error(w, "Something went wrong.", http.StatusInternalServerError)
		}()
		next.ServeHTTP(w, r)
	})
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

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	s.logger.Info("listening",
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

	s.logger.Info("shutting down",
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
