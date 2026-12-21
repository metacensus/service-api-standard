//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

// ListPapers answers NotFound for a topic that does not exist, the papers of
// one that does, and an empty list for one that holds none.
func TestUnsigned_ListPapersTopicMustExist(t *testing.T) {
	pool := pgtest.Fresh(t)
	ctx := context.Background()
	for _, id := range []string{"topic:with", "topic:without"} {
		if _, err := pool.Exec(ctx, `INSERT INTO topics (id, record) VALUES ($1, $2)`, id, `{"id": "`+id+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO publications (id, record) VALUES ('pub:one', '{"id": "pub:one"}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO papers (topic_id, id, publication_id, record) VALUES ('topic:with', 'paper:one', 'pub:one', '{"id": "paper:one", "topicId": "topic:with", "publicationId": "pub:one"}')`); err != nil {
		t.Fatal(err)
	}
	u := postgres.NewUnsigned(pool)

	if papers, err := u.ListPapers(ctx, "topic:with"); err != nil || len(papers) != 1 {
		t.Errorf("ListPapers(existing topic) = %d papers, %v; want 1, nil", len(papers), err)
	}
	if papers, err := u.ListPapers(ctx, "topic:without"); err != nil || papers == nil || len(papers) != 0 {
		t.Errorf("ListPapers(topic with no papers) = %v, %v; want an empty list, nil", papers, err)
	}
	if _, err := u.ListPapers(ctx, "topic:unknown"); store.KindOf(err) != store.NotFound {
		t.Errorf("ListPapers(unknown topic) = %v, want NotFound", err)
	}
}
