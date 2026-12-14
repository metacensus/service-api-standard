package server

import (
	"compress/gzip"
	"context"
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
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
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
			wantBody:   `{"ok":true}`,
			wantLog:    `"event":"request_completed"`,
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
			wantLog:    `"event":"request_panicked"`,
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
