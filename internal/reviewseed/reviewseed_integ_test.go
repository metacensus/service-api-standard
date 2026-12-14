//go:build integration

package reviewseed_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/reviewseed"
)

// TestLoad_EmbeddedMethodologyPassesStoreRules loads every dataset into
// Postgres twice: the store's own rules accept it, and a second boot holds it.
func TestLoad_EmbeddedMethodologyPassesStoreRules(t *testing.T) {
	reviews := postgres.NewReviews(pgtest.Fresh(t))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, name := range reviewseed.Names {
		for range 2 {
			if err := reviewseed.Load(t.Context(), name, empty{}, reviews, log); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	got, err := reviews.ListMethodologies(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(reviewseed.Names) {
		t.Errorf("methodologies = %d, want %d", len(got), len(reviewseed.Names))
	}
}

// empty holds no topic, so only the methodology loads.
type empty struct{ reviewseed.Records }

func (empty) ListTopics(context.Context) ([]*v1.TopicSigned, error) { return nil, nil }
