package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestNewFallback(t *testing.T) {
	tests := []struct {
		name      string
		perSecond rate.Limit
		replicas  int
		want      rate.Limit
	}{
		{name: "success - one replica keeps the whole rate", perSecond: 10, replicas: 1, want: 10},
		{name: "success - each of four replicas keeps a quarter", perSecond: 10, replicas: 4, want: 2.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := newFallback("pubmed", tt.perSecond, tt.replicas, slog.New(slog.DiscardHandler)).limiter.Limit(); got != tt.want {
				t.Errorf("limit = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestFallback_Wait: every call is counted, and the count is logged on the
// first call and then at most once a minute.
func TestFallback_Wait(t *testing.T) {
	var logs bytes.Buffer
	f := newFallback("pubmed", rate.Inf, 1, slog.New(slog.NewJSONHandler(&logs, nil)))
	start := time.Unix(1_800_000_000, 0)
	now := start
	f.now = func() time.Time { return now }

	steps := []struct {
		name          string
		at            time.Duration
		wantFallbacks float64 // the count logged, or 0 for no line
	}{
		{name: "success - the first call is logged", at: 0, wantFallbacks: 1},
		{name: "success - a call within the minute is counted, not logged", at: 30 * time.Second},
		{name: "success - a call a minute on is logged with every call counted", at: time.Minute, wantFallbacks: 3},
		{name: "success - the next call is not logged", at: time.Minute + time.Second},
	}
	for _, tt := range steps {
		t.Run(tt.name, func(t *testing.T) {
			logs.Reset()
			now = start.Add(tt.at)
			if err := f.Wait(t.Context()); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			line := strings.TrimSpace(logs.String())
			if tt.wantFallbacks == 0 {
				if line != "" {
					t.Errorf("logged %s, want nothing", line)
				}
				return
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(line), &got); err != nil {
				t.Fatalf("log line %q: %v", line, err)
			}
			if got["event"] != "provider_pacing_fallback" || got["provider"] != "pubmed" || got["fallbacks"] != tt.wantFallbacks {
				t.Errorf("logged %v, want event provider_pacing_fallback for pubmed with fallbacks %v", got, tt.wantFallbacks)
			}
		})
	}
}
