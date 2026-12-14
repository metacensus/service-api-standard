//go:build integration

package postgres_test

import (
	"testing"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

// A write queued behind the one that completes its run is refused once that
// commits: the run's lock serializes them, and the check after it reads the
// committed run-wide set.
func TestRuns_WriteQueuedBehindCompletionIsFinished(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	runs := postgres.NewRuns(pool)
	runID, topicID := store.NewID(store.RunID), store.NewID(store.TopicID)
	if err := runs.CreateRun(ctx, &v1.Run{Id: runID, TopicId: topicID}); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_review_sets (id, run_id, paper_id, record) VALUES ($1, $2, '', '{}')`, store.NewID(store.ReviewSetID), runID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		done <- runs.CreateResult(ctx, &v1.Result{Id: store.NewID(store.ResultID), TopicId: topicID, RunId: runID, PaperId: store.NewID(store.PaperID)})
	}()
	time.Sleep(300 * time.Millisecond) // let CreateResult queue on the run's lock
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; store.KindOf(err) != store.Finished {
		t.Errorf("CreateResult queued behind the run-wide set = %v, want Finished", err)
	}
}
