//go:build integration

package keyrequests_test

import (
	"testing"

	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"github.com/metacensus/service-api-standard/internal/keyrequests"
	"github.com/metacensus/service-api-standard/internal/valkeytest"
)

func TestKeyRequests_Conformance(t *testing.T) {
	storetest.RunKeyRequests(t, storetest.KeyRequestsHarness{
		Open: func(t *testing.T) store.KeyRequests {
			k, err := keyrequests.New(valkeytest.Config(t), signing.ParticipantPolicy(storetest.Origin), nil)
			if err != nil {
				t.Fatalf("keyrequests.New: %v", err)
			}
			t.Cleanup(k.Close)
			return k
		},
		Signatures:      storetest.Hard,
		Concurrent:      true,
		SessionVerifier: true,
	})
}
