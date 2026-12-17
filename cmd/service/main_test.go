package main

import (
	"strings"
	"testing"

	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/service-api-standard/internal/config"
)

// TestServiceConfigCarriesRateLimits: the limits' switch and the proxy hop
// count reach the handlers.
func TestServiceConfigCarriesRateLimits(t *testing.T) {
	got := serviceConfig(nil, &config.Config{TrustedProxyHops: 1, RateLimitDisabled: true}, "http://pubmed.invalid", "http://doi.invalid").RateLimits
	if want := (service.RateLimits{Disabled: true, TrustedProxyHops: 1}); got != want {
		t.Errorf("RateLimits = %+v, want %+v", got, want)
	}
}

func TestStoreOptions(t *testing.T) {
	if got := storeOptions(&config.Config{}); len(got) != 0 {
		t.Errorf("storeOptions with the flag off = %d options, want none", len(got))
	}
	if got := storeOptions(&config.Config{EveryUserMember: true}); len(got) != 1 {
		t.Errorf("storeOptions with the flag on = %d options, want 1", len(got))
	}
}

// TestOpenDatabaseUsesMigrationURL: with MigrationURL set the migrations run
// over it first, so its failure stops the boot before the serving URL is tried;
// unset, the serving URL is the one tried.
func TestOpenDatabaseUsesMigrationURL(t *testing.T) {
	const serve = "postgres://s:s@127.0.0.1:1/x?sslmode=disable&connect_timeout=1"
	const migrate = "postgres://m:m@127.0.0.1:2/x?sslmode=disable&connect_timeout=1"
	tests := []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"migration url set", config.Config{DatabaseURL: serve, MigrationURL: migrate}, "migration database"},
		{"migration url unset", config.Config{DatabaseURL: serve}, ":1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool, err := openDatabase(t.Context(), &tt.cfg)
			if err == nil {
				pool.Close()
				t.Fatal("openDatabase succeeded against an unreachable database")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q lacks %q", err, tt.want)
			}
			if tt.cfg.MigrationURL == "" && strings.Contains(err.Error(), "migration database") {
				t.Errorf("error %q names the migration database with none set", err)
			}
		})
	}
}
