//go:build integration

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

const recorder = "user:0192a642-817d-7a3e-a282-d7a282ebd485"

// topicStore is the store.Store the run routes consult: one topic, whose
// member is the recorder and whose one paper is paper. Nothing else of it is
// reached.
type topicStore struct{ store.Store }

func (topicStore) GetTopic(_ context.Context, id string) (*v1.TopicSigned, error) {
	if id != topic {
		return nil, store.NotFound
	}
	return &v1.TopicSigned{Id: id}, nil
}

func (topicStore) GetMember(_ context.Context, topicID, userID string) (*v1.Member, error) {
	if topicID != topic || userID != recorder {
		return nil, store.NotFound
	}
	return &v1.Member{}, nil
}

func (topicStore) GetPaper(_ context.Context, topicID, paperID string) (*v1.PaperSigned, error) {
	if topicID != topic || paperID != paper {
		return nil, store.NotFound
	}
	return &v1.PaperSigned{Id: paperID}, nil
}

// TestLoad_TheServerTakesTheRun loads the fixture through library-api's
// handlers over this repository's Postgres store of runs: every request
// passes the server's checks, and the run-wide set completes the run.
func TestLoad_TheServerTakesTheRun(t *testing.T) {
	ctx := context.Background()
	sessions := auth.NewMemorySessions()
	tokens, err := sessions.Issue(ctx, recorder)
	if err != nil {
		t.Fatal(err)
	}
	runs := postgres.NewRuns(pgtest.Shared(t))
	mux := http.NewServeMux()
	service.New(service.Config{Store: topicStore{}, Runs: runs, Sessions: sessions, BcryptCost: 4}).
		Register(server.StdMux{ServeMux: mux}, &server.Runtime{Prefix: routes.Prefix})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	if err := loadInto(t, srv.URL, tokens.Access); err != nil {
		t.Fatalf("the server refused the run: %v", err)
	}
	held, err := runs.ListRuns(ctx, topic)
	if err != nil || len(held) == 0 {
		t.Fatalf("ListRuns = %d runs, %v", len(held), err)
	}
	r := held[len(held)-1]
	if r.GetUserId() != recorder {
		t.Errorf("recorder = %q", r.GetUserId())
	}
	sets, err := runs.ListReviewSets(ctx, topic, r.GetId(), "")
	if err != nil || len(sets) != 2 {
		t.Fatalf("ListReviewSets = %d sets, %v; want the paper's and the run's", len(sets), err)
	}

	// The run is complete: a second load into it writes nothing new.
	if err := loadInto(t, srv.URL, tokens.Access, "-run", r.GetId()); err != nil {
		t.Errorf("loading into the complete run: %v", err)
	}
	if err := loadInto(t, srv.URL, "not-a-token"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("an unknown token: %v, want 401", err)
	}
}
