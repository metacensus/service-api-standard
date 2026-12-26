package main

import (
	"testing"

	"github.com/metacensus/service-api-standard/internal/config"
)

func TestStoreOptions(t *testing.T) {
	if got := storeOptions(&config.Config{}); len(got) != 0 {
		t.Errorf("storeOptions with the flag off = %d options, want none", len(got))
	}
	if got := storeOptions(&config.Config{EveryUserMember: true}); len(got) != 1 {
		t.Errorf("storeOptions with the flag on = %d options, want 1", len(got))
	}
}
