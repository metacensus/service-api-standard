//go:build integration

package main

import (
	"fmt"
	"net/url"
	"testing"

	"github.com/metacensus/service-api-standard/internal/config"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

// TestOpenDatabaseMigratesOverMigrationURL: the serving role cannot create
// objects, so the boot succeeds only when the migrations run over the owner's
// URL and not over the serving pool.
func TestOpenDatabaseMigratesOverMigrationURL(t *testing.T) {
	owner := pgtest.Fresh(t)
	for _, stmt := range []string{
		`CREATE ROLE app LOGIN PASSWORD 'app'`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO app`,
	} {
		if _, err := owner.Exec(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	c := owner.Config().ConnConfig
	dsn := func(user, password string) string {
		u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password), Host: fmt.Sprintf("%s:%d", c.Host, c.Port), Path: c.Database, RawQuery: "sslmode=disable"}
		return u.String()
	}
	ownerURL, appURL := dsn(c.User, c.Password), dsn("app", "app")

	t.Run("migration url set", func(t *testing.T) {
		pool, err := openDatabase(t.Context(), &config.Config{DatabaseURL: appURL, MigrationURL: ownerURL})
		if err != nil {
			t.Fatalf("openDatabase: %v", err)
		}
		defer pool.Close()
		var n int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
			t.Errorf("query over the serving pool: %v", err)
		}
	})
	t.Run("migration url unset", func(t *testing.T) {
		if pool, err := openDatabase(t.Context(), &config.Config{DatabaseURL: appURL}); err == nil {
			pool.Close()
			t.Fatal("openDatabase migrated over the serving role")
		}
	})
}
