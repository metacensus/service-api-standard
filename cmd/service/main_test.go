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
