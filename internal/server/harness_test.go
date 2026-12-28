package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/metacensus/library-api/go/auth"
	"github.com/metacensus/library-api/go/kit"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"
)

// fakeStore stands in for persistence. Embedding the nil interface makes any
// store call a loud panic: these tests reach routing, never the store.
type fakeStore struct{ store.Store }

// logBuffer is a goroutine-safe io.Writer.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type harness struct {
	t    *testing.T
	http *httptest.Server
	logs *logBuffer
}

// newHarness serves the shell over api, ready on checks; nil means the real
// handlers.
func newHarness(t *testing.T, api Registrar, checks ...kit.Check) *harness {
	t.Helper()
	if api == nil {
		api = service.New(service.Config{Store: &fakeStore{}, Sessions: auth.NewMemorySessions(), Challenges: auth.NewMemoryChallenges(auth.ChallengeConfig{})})
	}

	logs := &logBuffer{}
	ts := httptest.NewServer(New(0, api, kit.NewLogger(logs), checks...).Handler())
	t.Cleanup(ts.Close)
	return &harness{t: t, http: ts, logs: logs}
}

func (h *harness) do(method, path string) (int, string) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.http.URL+path, nil)
	if err != nil {
		h.t.Fatalf("NewRequest: %v", err)
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}
