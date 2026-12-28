package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/kit"
	apiserver "github.com/metacensus/library-api/go/server"

	"github.com/metacensus/service-api-standard/internal/config"
	"github.com/metacensus/service-api-standard/internal/server"
)

func TestStoreOptions(t *testing.T) {
	if got := storeOptions(&config.Config{}); len(got) != 0 {
		t.Errorf("storeOptions with the flag off = %d options, want none", len(got))
	}
	if got := storeOptions(&config.Config{EveryUserMember: true}); len(got) != 1 {
		t.Errorf("storeOptions with the flag on = %d options, want 1", len(got))
	}
}

// noRoutes mounts nothing under the prefix.
type noRoutes struct{}

func (noRoutes) Register(apiserver.Mux, *apiserver.Runtime) {}

// /readyz fails while Postgres is down: the pool's address has nothing
// listening on it.
func TestPostgresReady_FailsWhilePostgresIsDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	pool, err := pgxpool.New(t.Context(), "postgres://service@"+addr+"/service?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ts := httptest.NewServer(server.New(0, noRoutes{}, kit.NewLogger(&strings.Builder{}), postgresReady(pool)).Handler())
	t.Cleanup(ts.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := kit.ReadAll(resp.Body, 1<<10)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "postgres") {
		t.Errorf("GET /readyz = %d %q, want 503 naming postgres", resp.StatusCode, body)
	}
}
