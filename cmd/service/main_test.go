package main

import (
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
