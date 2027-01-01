package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/metacensus/library-api/go/auth"
	"github.com/metacensus/library-api/go/kit"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/encoding/protojson"
)

// panicking mounts one route that panics.
type panicking struct{}

func (panicking) Register(mux apiserver.Mux, rt *apiserver.Runtime) {
	mux.Method(http.MethodGet, rt.Prefix+"/boom", http.HandlerFunc(
		func(http.ResponseWriter, *http.Request) { panic("secret detail") }))
}

func TestServer_Handler(t *testing.T) {
	tests := []struct {
		name       string
		api        Registrar
		method     string
		path       string
		wantStatus int
		wantBody   string
		wantLog    string
	}{
		{
			name:       "success - healthz is outside the prefix",
			method:     http.MethodGet,
			path:       "/healthz",
			wantStatus: http.StatusOK,
			wantBody:   "ok",
			wantLog:    `"msg":"access"`,
		},
		{
			name:       "success - api healthcheck is reachable under the prefix",
			method:     http.MethodGet,
			path:       routes.Prefix + "/healthcheck",
			wantStatus: http.StatusOK,
		},
		{
			name:       "error - authenticated route without a token is 401",
			method:     http.MethodGet,
			path:       routes.Prefix + "/self",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "error - api route outside the prefix is 404",
			method:     http.MethodGet,
			path:       "/healthcheck",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "error - healthz does not move under the prefix",
			method:     http.MethodGet,
			path:       routes.Prefix + "/healthz",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "error - healthz is GET only",
			method:     http.MethodPost,
			path:       "/healthz",
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "error - a panicking handler is a 500 that leaks nothing",
			api:        panicking{},
			method:     http.MethodGet,
			path:       routes.Prefix + "/boom",
			wantStatus: http.StatusInternalServerError,
			wantLog:    `"msg":"error response"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.api)

			status, body := h.do(tt.method, tt.path)

			if status != tt.wantStatus {
				t.Errorf("status = %d, want %d (body %q)", status, tt.wantStatus, body)
			}
			if !strings.Contains(body, tt.wantBody) {
				t.Errorf("body = %q, want it to contain %q", body, tt.wantBody)
			}
			if strings.Contains(body, "secret detail") {
				t.Errorf("body leaked the panic value: %q", body)
			}
			if !strings.Contains(h.logs.String(), tt.wantLog) {
				t.Errorf("log = %q, want it to contain %q", h.logs.String(), tt.wantLog)
			}
		})
	}
}

// blocking mounts a route that signals it has started, then holds until
// released.
type blocking struct{ started, release chan struct{} }

func (b blocking) Register(mux apiserver.Mux, rt *apiserver.Runtime) {
	mux.Method(http.MethodGet, rt.Prefix+"/slow", http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			close(b.started)
			<-b.release
		}))
}

func TestServer_Run(t *testing.T) {
	// Reserve a free port, then release it for Run to bind.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	api := blocking{started: make(chan struct{}), release: make(chan struct{})}
	srv := New(port, api, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()

	// No keep-alive: Shutdown waits up to 5s on a connection that never sent a request.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("healthz = %d", resp.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never came up: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	slowStatus := make(chan int, 1)
	go func() {
		resp, err := client.Get(base + routes.Prefix + "/slow")
		if err != nil {
			slowStatus <- 0
			return
		}
		resp.Body.Close()
		slowStatus <- resp.StatusCode
	}()
	<-api.started

	cancel()
	select {
	case err := <-done:
		t.Fatalf("Run returned %v while a request was in flight", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(api.release)

	if got := <-slowStatus; got != http.StatusOK {
		t.Errorf("in-flight request = %d, want 200", got)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the request finished")
	}
}

// unimplemented mounts the run, publication and topic routes over no store.
type unimplemented struct{}

func (unimplemented) Register(mux apiserver.Mux, rt *apiserver.Runtime) {
	apiserver.RegisterRunRoutes(mux, rt, apiserver.UnimplementedRunRoutes{})
	apiserver.RegisterPublicationRoutes(mux, rt, apiserver.UnimplementedPublicationRoutes{})
	apiserver.RegisterTopicRoutes(mux, rt, apiserver.UnimplementedTopicRoutes{})
}

// Each route takes a body at its cap and refuses one byte more.
func TestServer_BodyCaps(t *testing.T) {
	upload := apiserver.DefaultMaxBodyBytes + (apiserver.DefaultMaxFileBytes+2)/3*4
	run := routes.Prefix + "/topic/topc:1/run"
	tests := []struct {
		name string
		path string
		cap  int64
	}{
		{name: "CreateResult", path: run + "/run:1/result", cap: RunBodyBytes},
		{name: "CreateVocabulary", path: run + "/run:1/vocabulary", cap: RunBodyBytes},
		{name: "CreateReviewSet", path: run + "/run:1/review-set", cap: RunBodyBytes},
		{name: "CreateRun", path: run, cap: apiserver.DefaultMaxBodyBytes},
		{name: "CreateJudgment", path: run + "/run:1/judgment", cap: apiserver.DefaultMaxBodyBytes},
		{name: "CreateTopic", path: routes.Prefix + "/topic", cap: apiserver.DefaultMaxBodyBytes},
		{name: "CreatePublicationFile", path: routes.Prefix + "/publication-version/pubv:1/file", cap: upload},
	}
	h := New(0, unimplemented{}, slog.New(slog.DiscardHandler)).Handler()
	post := func(path string, size int64) *httptest.ResponseRecorder {
		// Whitespace pads a valid empty message to size.
		body := "{" + strings.Repeat(" ", int(size)-2) + "}"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return rec
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := post(tt.path, tt.cap); rec.Code == http.StatusRequestEntityTooLarge {
				t.Errorf("%d bytes = 413, want the body read: %s", tt.cap, rec.Body.String())
			}
			rec := post(tt.path, tt.cap+1)
			want := fmt.Sprintf("exceeds %d bytes", tt.cap)
			if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "body_too_large") || !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%d bytes = %d %s, want 413 body_too_large naming %q", tt.cap+1, rec.Code, rec.Body.String(), want)
			}
		})
	}
}

// sizable mounts one route that answers with body, typed contentType.
type sizable struct{ contentType, body string }

func (s sizable) Register(mux apiserver.Mux, rt *apiserver.Runtime) {
	mux.Method(http.MethodGet, rt.Prefix+"/big", http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", s.contentType)
			_, _ = io.WriteString(w, s.body)
		}))
}

func TestServer_Compression(t *testing.T) {
	big := `{"items":[` + strings.Repeat(`{"field":"value","evidenceKeys":["k"]},`, 2000) + `{}]}`
	const json = "application/json"
	tests := []struct {
		name         string
		contentType  string
		body         string
		accept       string
		wantEncoding string
	}{
		{name: "success - a large JSON body is gzipped when the client accepts gzip", contentType: json, body: big, accept: "gzip", wantEncoding: "gzip"},
		{name: "success - a large JSON body is zstd when the client accepts both", contentType: json, body: big, accept: "gzip, deflate, br, zstd", wantEncoding: "zstd"},
		{name: "success - a large JSON body is sent as is when the client accepts neither", contentType: json, body: big, accept: "identity"},
		{name: "success - a small JSON body is sent as is", contentType: json, body: `{"ok":true}`, accept: "gzip"},
		{name: "success - a large PDF is sent as is", contentType: "application/pdf", body: big, accept: "gzip, zstd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(New(0, sizable{tt.contentType, tt.body}, slog.New(slog.DiscardHandler)).Handler())
			t.Cleanup(ts.Close)
			req, err := http.NewRequest(http.MethodGet, ts.URL+routes.Prefix+"/big", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			// Set by hand, so the transport hands back the body as sent.
			req.Header.Set("Accept-Encoding", tt.accept)

			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()

			var body io.Reader = resp.Body
			switch got := resp.Header.Get("Content-Encoding"); {
			case got != tt.wantEncoding:
				t.Fatalf("Content-Encoding = %q, want %q", got, tt.wantEncoding)
			case got == "gzip":
				zr, err := gzip.NewReader(resp.Body)
				if err != nil {
					t.Fatalf("gzip.NewReader: %v", err)
				}
				body = zr
			case got == "zstd":
				zr, err := zstd.NewReader(resp.Body)
				if err != nil {
					t.Fatalf("zstd.NewReader: %v", err)
				}
				defer zr.Close()
				body = zr
			}
			got, err := io.ReadAll(body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if string(got) != tt.body {
				t.Errorf("body differs from what the handler wrote: got %d bytes, want %d", len(got), len(tt.body))
			}
		})
	}
}

// faulting mounts the topic routes over handlers that fail with err.
type faulting struct{ err error }

type faultingTopics struct {
	apiserver.UnimplementedTopicRoutes
	err error
}

func (f faulting) Register(mux apiserver.Mux, rt *apiserver.Runtime) {
	apiserver.RegisterTopicRoutes(mux, rt, faultingTopics{err: f.err})
}

func (f faultingTopics) GetTopic(context.Context, *v1.TopicGetRequest) (*v1.TopicSigned, error) {
	return nil, f.err
}

func (f faultingTopics) CreateTopic(context.Context, *v1.TopicCreateRequest) (*v1.TopicSigned, error) {
	return nil, f.err
}

// Each 5xx a generated route answers is logged once at error, with the status
// and error behind it and nothing of the request, beside its access line,
// which names the route by its pattern; a 4xx logs no error line.
func TestServer_LogsTheErrorBehindEach5xx(t *testing.T) {
	const (
		bodyMarker = "body-marker-9f3a"
		pathMarker = "path-marker-4c1d"
	)
	tests := []struct {
		name       string
		err        error
		method     string
		path       string
		body       string
		wantStatus int
		wantRoute  string
		wantError  string
	}{
		{
			name:       "error - a plain error is a 500, logged once with its error",
			err:        errors.New("connection refused"),
			method:     http.MethodPost,
			path:       routes.Prefix + "/topic",
			body:       `{"content":{"name":"` + bodyMarker + `"},"userSignature":{}}`,
			wantStatus: http.StatusInternalServerError,
			wantRoute:  "POST " + routes.Prefix + "/topic",
			wantError:  "connection refused",
		},
		{
			name:       "error - a *server.Error 503 is logged with its code",
			err:        &apiserver.Error{Status: http.StatusServiceUnavailable, Code: routes.CodeUnavailable, Message: "store down", Err: errors.New("dial tcp: refused")},
			method:     http.MethodGet,
			path:       routes.Prefix + "/topic/" + pathMarker,
			wantStatus: http.StatusServiceUnavailable,
			wantRoute:  "GET " + routes.Prefix + "/topic/{topicId}",
			wantError:  "store down",
		},
		{
			name:       "error - a 4xx logs no error line",
			err:        &apiserver.Error{Status: http.StatusNotFound, Code: routes.CodeNotFound, Message: "no such topic"},
			method:     http.MethodGet,
			path:       routes.Prefix + "/topic/" + pathMarker,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "error - a 4xx on a write logs no error line",
			err:        &apiserver.Error{Status: http.StatusConflict, Code: routes.CodeStaleRevision, Message: "stale"},
			method:     http.MethodPost,
			path:       routes.Prefix + "/topic",
			body:       `{"content":{"name":"` + bodyMarker + `"},"userSignature":{}}`,
			wantStatus: http.StatusConflict,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, faulting{err: tt.err})
			req, err := http.NewRequest(tt.method, h.http.URL+tt.path, strings.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := h.http.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tt.wantStatus, b)
			}

			var failed, access []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
				for _, leaked := range []string{bodyMarker, pathMarker} {
					if strings.Contains(line, leaked) {
						t.Errorf("a log line carries the request's %q: %s", leaked, line)
					}
				}
				var entry map[string]any
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatalf("log line %q: %v", line, err)
				}
				switch entry["msg"] {
				case "error response":
					failed = append(failed, entry)
				case "access":
					access = append(access, entry)
				}
			}

			if tt.wantRoute == "" {
				if len(failed) != 0 {
					t.Fatalf("error lines = %v, want none", failed)
				}
				return
			}
			if len(failed) != 1 || len(access) != 1 {
				t.Fatalf("error lines = %v, access lines = %v, want one of each", failed, access)
			}
			got := failed[0]
			if got["level"] != "ERROR" || got["status"] != float64(tt.wantStatus) || got["request_id"] != access[0]["request_id"] {
				t.Errorf("line = %v, want ERROR with status %d and the access line's request id", got, tt.wantStatus)
			}
			if msg, _ := got["err"].(string); !strings.Contains(msg, tt.wantError) {
				t.Errorf("err = %q, want it to contain %q", msg, tt.wantError)
			}
			if access[0]["route"] != tt.wantRoute {
				t.Errorf("access route = %v, want %s", access[0]["route"], tt.wantRoute)
			}
		})
	}
}

// Each request writes one access line, naming the route by the pattern it
// matched and carrying the request id the response echoes: the caller's, when
// it sends a well-formed one, or one minted.
func TestServer_AccessLog(t *testing.T) {
	const pathMarker = "path-marker-4c1d"
	tests := []struct {
		name      string
		path      string
		inbound   string
		wantRoute string
		wantID    string
	}{
		{"success - a route names its pattern, not its path", routes.Prefix + "/topic/" + pathMarker, "", "GET " + routes.Prefix + "/topic/{topicId}", ""},
		{"success - the caller's request id is kept", routes.Prefix + "/healthcheck", "caller-id-1", "GET " + routes.Prefix + "/healthcheck", "caller-id-1"},
		{"success - a malformed request id is replaced", "/healthz", "not an id", "GET /healthz", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, nil)
			req, err := http.NewRequest(http.MethodGet, h.http.URL+tt.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tt.inbound != "" {
				req.Header.Set(kit.RequestIDHeader, tt.inbound)
			}
			resp, err := h.http.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			echoed := resp.Header.Get(kit.RequestIDHeader)
			if echoed == "" || (tt.wantID != "" && echoed != tt.wantID) || echoed == tt.inbound && tt.wantID == "" {
				t.Errorf("%s = %q, want %q or a minted one", kit.RequestIDHeader, echoed, tt.wantID)
			}

			var access []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
				var entry map[string]any
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatalf("log line %q: %v", line, err)
				}
				if entry["msg"] == "access" {
					access = append(access, entry)
				}
			}
			if len(access) != 1 {
				t.Fatalf("access lines = %v, want exactly one", access)
			}
			got := access[0]
			if got["route"] != tt.wantRoute || got["request_id"] != echoed {
				t.Errorf("access line = %v, want route %s and request_id %s", got, tt.wantRoute, echoed)
			}
			if strings.Contains(h.logs.String(), pathMarker) {
				t.Errorf("the log carries the raw path: %s", h.logs.String())
			}
		})
	}
}

// /readyz answers 200 while every check passes, and 503 naming the one that
// fails; /healthz answers 200 either way.
func TestServer_Readiness(t *testing.T) {
	down := kit.Check{Name: "postgres", Timeout: time.Second, Ping: func(context.Context) error { return errors.New("connection refused") }}
	up := kit.Check{Name: "postgres", Timeout: time.Second, Ping: func(context.Context) error { return nil }}
	tests := []struct {
		name       string
		check      kit.Check
		path       string
		wantStatus int
		wantBody   string
	}{
		{"success - ready while the check passes", up, "/readyz", http.StatusOK, "ok"},
		{"error - not ready while the check fails", down, "/readyz", http.StatusServiceUnavailable, "postgres"},
		{"success - live while the check fails", down, "/healthz", http.StatusOK, "ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, nil, tt.check)
			status, body := h.do(http.MethodGet, tt.path)
			if status != tt.wantStatus || !strings.Contains(body, tt.wantBody) {
				t.Errorf("GET %s = %d %q, want %d containing %q", tt.path, status, body, tt.wantStatus, tt.wantBody)
			}
		})
	}
}

// found answers every identifier lookup with one publication, recording what
// it was asked.
type found struct {
	store.Unsigned
	pub   *v1.Publication
	asked []*v1.Identifier
}

func (f *found) FindPublicationByIdentifiers(_ context.Context, ids []*v1.Identifier) (*v1.Publication, error) {
	f.asked = ids
	return f.pub, nil
}

// The real handlers answer the file cap each Register call enforces.
func TestServer_HealthcheckFileCap(t *testing.T) {
	h := newHarness(t, nil)

	status, body := h.do(http.MethodGet, routes.Prefix+"/healthcheck")

	var got v1.HealthcheckResponse
	if err := protojson.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("healthcheck body %q: %v", body, err)
	}
	if status != http.StatusOK || int64(got.GetMaxFileBytes()) != apiserver.DefaultMaxFileBytes {
		t.Errorf("healthcheck = %d, maxFileBytes %d, want 200 and %d", status, got.GetMaxFileBytes(), apiserver.DefaultMaxFileBytes)
	}
}

// A publication posted with scheme Unspecified and a DOI-shaped value is
// answered under the DOI scheme, not refused.
func TestServer_CreatePublicationReadsScheme(t *testing.T) {
	const doi = "10.1000/xyz123"
	held := &v1.Publication{Id: "pub:1", Identifiers: []*v1.Identifier{{Scheme: v1.Identifier_Doi, Value: doi}}}
	st := &found{pub: held}
	sessions := auth.NewMemorySessions()
	tokens, err := sessions.IssueWithKey(context.Background(), "user:1", "key-1")
	if err != nil {
		t.Fatalf("IssueWithKey: %v", err)
	}
	api := service.New(service.Config{Store: &fakeStore{}, Unsigned: st, Sessions: sessions, Challenges: auth.NewMemoryChallenges(auth.ChallengeConfig{})})
	ts := httptest.NewServer(New(0, api, slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(ts.Close)
	req, err := http.NewRequest(http.MethodPost, ts.URL+routes.Prefix+"/publication",
		strings.NewReader(`{"identifier":{"scheme":"Unspecified","value":"`+doi+`"}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tokens.Access)
	req.Header.Set("Content-Type", "application/json")

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	if len(st.asked) != 1 || st.asked[0].GetScheme() != v1.Identifier_Doi || st.asked[0].GetValue() != doi {
		t.Errorf("looked up %v, want the DOI %s", st.asked, doi)
	}
}
