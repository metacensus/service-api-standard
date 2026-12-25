//go:build integration

package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/metacensus/service-api-standard/internal/valkeytest"
)

// TestPace_FallsBackWhileTheStoreIsDown: a provider's calls are paced in the
// store, and once it is down at this replica's share, logged.
func TestPace_FallsBackWhileTheStoreIsDown(t *testing.T) {
	var logs bytes.Buffer
	store, stop := valkeytest.Outage(t)
	wait := pace(store, "pubmed", 10, 2, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err := wait(t.Context()); err != nil || logs.Len() != 0 {
		t.Fatalf("Wait with the store up = %v, logged %q; want nil and nothing", err, logs.String())
	}
	stop()
	start := time.Now()
	if err := wait(t.Context()); err != nil {
		t.Fatalf("Wait with the store down = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Wait with the store down took %v, want it bounded by the store's timeout", elapsed)
	}
	if !strings.Contains(logs.String(), `"event":"provider_pacing_fallback"`) {
		t.Errorf("logged %q, want provider_pacing_fallback", logs.String())
	}
}
