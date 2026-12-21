//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

func TestMigrate_Idempotent(t *testing.T) {
	pool := pgtest.Fresh(t)
	ctx := context.Background()

	var before int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("re-running Migrate: %v", err)
	}
	var after int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before == 0 || after != before {
		t.Errorf("schema_migrations rows = %d then %d, want equal and non-zero", before, after)
	}
}

func TestMigrate_Concurrent(t *testing.T) {
	pool := pgtest.Fresh(t)
	if _, err := pool.Exec(context.Background(), `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}

	const replicas = 8
	errs := make(chan error, replicas)
	var wg sync.WaitGroup
	for range replicas {
		wg.Go(func() { errs <- postgres.Migrate(context.Background(), pool) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent Migrate: %v", err)
		}
	}
}

// TestMigrate_PublicationIdentifiers holds that a publication stored with
// doi and pmid columns and a record that lists no identifiers, or only some,
// is indexed and rewritten by the migration that replaces the columns.
func TestMigrate_PublicationIdentifiers(t *testing.T) {
	pool := pgtest.Fresh(t)
	ctx := context.Background()
	for _, stmt := range []string{
		`DROP TABLE publication_identifiers`,
		`ALTER TABLE publications ADD COLUMN doi text UNIQUE, ADD COLUMN pmid text UNIQUE`,
		`DELETE FROM schema_migrations WHERE version = 5`,
		`INSERT INTO publications (id, doi, pmid, record) VALUES
			('publication:bare', '10.1000/bare', '11', '{"id":"publication:bare","doi":"10.1000/bare","pmid":"11"}'),
			('publication:partial', '10.1000/partial', NULL,
			 '{"id":"publication:partial","doi":"10.1000/partial","identifiers":[{"scheme":"Arxiv","value":"2101.00001"}]}'),
			('publication:listed', NULL, '33',
			 '{"id":"publication:listed","pmid":"33","identifiers":[{"scheme":"Pmid","value":"33"}]}'),
			('publication:empty', '10.1000/empty', NULL,
			 '{"id":"publication:empty","doi":"10.1000/empty","identifiers":[]}'),
			('publication:pmc', NULL, '44',
			 '{"id":"publication:pmc","pmid":"44","identifiers":[{"scheme":"Pmcid","value":"PMC44"}]}')`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	rows, err := pool.Query(ctx, `SELECT publication_id || ' ' || scheme || ' ' || value FROM publication_identifiers ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"publication:bare Doi 10.1000/bare",
		"publication:bare Pmid 11",
		"publication:empty Doi 10.1000/empty",
		"publication:listed Pmid 33",
		"publication:partial Arxiv 2101.00001",
		"publication:partial Doi 10.1000/partial",
		"publication:pmc Pmcid PMC44",
		"publication:pmc Pmid 44",
	}
	if !slices.Equal(got, want) {
		t.Errorf("publication_identifiers = %q, want %q", got, want)
	}

	for id, want := range map[string]string{
		"publication:bare":    `[{"scheme":"Doi","value":"10.1000/bare"},{"scheme":"Pmid","value":"11"}]`,
		"publication:partial": `[{"scheme":"Arxiv","value":"2101.00001"},{"scheme":"Doi","value":"10.1000/partial"}]`,
		"publication:listed":  `[{"scheme":"Pmid","value":"33"}]`,
		"publication:empty":   `[{"scheme":"Doi","value":"10.1000/empty"}]`,
		"publication:pmc":     `[{"scheme":"Pmcid","value":"PMC44"},{"scheme":"Pmid","value":"44"}]`,
	} {
		var ids string
		if err := pool.QueryRow(ctx, `SELECT (record -> 'identifiers')::text FROM publications WHERE id = $1`, id).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		if !jsonEqual(t, ids, want) {
			t.Errorf("%s identifiers = %s, want %s", id, ids, want)
		}
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(x, y)
}

// Migration 7 moves a record's doi and pmid keys into its identifiers where
// none holds the value, and removes both keys, so the strict decode reads it.
func TestMigrate_StripsPublicationDoiAndPmid(t *testing.T) {
	pool := pgtest.Fresh(t)
	ctx := context.Background()
	records := map[string]string{
		"pub:keys-only":  `{"id": "pub:keys-only", "doi": "10.1000/a", "pmid": "1"}`,
		"pub:both":       `{"id": "pub:both", "doi": "10.1000/b", "identifiers": [{"scheme": "Doi", "value": "10.1000/b"}]}`,
		"pub:other-doi":  `{"id": "pub:other-doi", "doi": "10.1000/c", "identifiers": [{"scheme": "Doi", "value": "10.1000/d"}]}`,
		"pub:identifier": `{"id": "pub:identifier", "identifiers": [{"scheme": "Arxiv", "value": "2101.00001"}]}`,
		"pub:pmid-only":  `{"id": "pub:pmid-only", "doi": "", "pmid": "2", "identifiers": [{"scheme": "Pmid", "value": "2"}]}`,
	}
	for id, doc := range records {
		if _, err := pool.Exec(ctx, `INSERT INTO publications (id, record) VALUES ($1, $2)`, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = 7`); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	want := map[string]string{
		"pub:keys-only":  `{"id": "pub:keys-only", "identifiers": [{"scheme": "Doi", "value": "10.1000/a"}, {"scheme": "Pmid", "value": "1"}]}`,
		"pub:both":       `{"id": "pub:both", "identifiers": [{"scheme": "Doi", "value": "10.1000/b"}]}`,
		"pub:other-doi":  `{"id": "pub:other-doi", "identifiers": [{"scheme": "Doi", "value": "10.1000/d"}, {"scheme": "Doi", "value": "10.1000/c"}]}`,
		"pub:identifier": records["pub:identifier"],
		"pub:pmid-only":  `{"id": "pub:pmid-only", "identifiers": [{"scheme": "Pmid", "value": "2"}]}`,
	}
	for id, w := range want {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT record = $2::jsonb FROM publications WHERE id = $1`, id, w).Scan(&ok); err != nil || !ok {
			t.Errorf("record %s after Migrate does not equal %s (err %v)", id, w, err)
		}
		if _, err := postgres.NewUnsigned(pool).GetPublication(ctx, id); err != nil {
			t.Errorf("GetPublication(%s) after Migrate: %v", id, err)
		}
	}
}

func TestMigrate_PublicationDateParts(t *testing.T) {
	pool := pgtest.Fresh(t)
	ctx := context.Background()
	const topicID = "topic:dates"
	if _, err := pool.Exec(ctx, `INSERT INTO topics (id, record) VALUES ($1, $2)`, topicID, `{"id": "topic:dates"}`); err != nil {
		t.Fatal(err)
	}
	records := map[string]string{
		"pub:full":    `{"id": "pub:full", "published": "2021 Mar 4"}`,
		"pub:year":    `{"id": "pub:year", "published": "2019"}`,
		"pub:number":  `{"id": "pub:number", "published": "2020 11 30"}`,
		"pub:range":   `{"id": "pub:range", "published": "2021 Mar-Apr"}`,
		"pub:empty":   `{"id": "pub:empty", "published": ""}`,
		"pub:current": `{"id": "pub:current", "published": {"year": "2022", "season": "Spring"}}`,
	}
	for id, doc := range records {
		if _, err := pool.Exec(ctx, `INSERT INTO publications (id, record) VALUES ($1, $2)`, id, doc); err != nil {
			t.Fatal(err)
		}
		paper := `{"id": "paper:` + id + `", "topicId": "` + topicID + `", "publicationId": "` + id + `", "publication": ` + doc + `}`
		if _, err := pool.Exec(ctx, `INSERT INTO papers (topic_id, id, publication_id, record) VALUES ($1, $2, $3, $4)`, topicID, "paper:"+id, id, paper); err != nil {
			t.Fatal(err)
		}
	}
	store := postgres.NewUnsigned(pool)
	if _, err := store.ListPapers(ctx, topicID); err == nil {
		t.Errorf("ListPapers before the migration succeeded, want the strict decode to refuse an old published")
	}
	if _, err := store.GetPublication(ctx, "pub:full"); err == nil {
		t.Errorf("GetPublication before the migration succeeded, want the strict decode to refuse an old published")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = 18`); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	want := map[string]string{
		"pub:full":    `{"id": "pub:full", "published": {"year": "2021", "month": "Mar", "day": "4"}}`,
		"pub:year":    `{"id": "pub:year", "published": {"year": "2019"}}`,
		"pub:number":  `{"id": "pub:number", "published": {"year": "2020", "month": "11", "day": "30"}}`,
		"pub:range":   `{"id": "pub:range", "published": {"medlineDate": "2021 Mar-Apr"}}`,
		"pub:empty":   `{"id": "pub:empty"}`,
		"pub:current": records["pub:current"],
	}
	for id, w := range want {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT record = $2::jsonb FROM publications WHERE id = $1`, id, w).Scan(&ok); err != nil || !ok {
			t.Errorf("record %s after Migrate does not equal %s (err %v)", id, w, err)
		}
		if _, err := store.GetPublication(ctx, id); err != nil {
			t.Errorf("GetPublication(%s) after Migrate: %v", id, err)
		}
		var paperOK bool
		wantPaper := `{"id": "paper:` + id + `", "topicId": "` + topicID + `", "publicationId": "` + id + `"}`
		if err := pool.QueryRow(ctx, `SELECT record = $2::jsonb FROM papers WHERE id = $1`, "paper:"+id, wantPaper).Scan(&paperOK); err != nil || !paperOK {
			t.Errorf("paper of %s after Migrate does not equal %s (err %v)", id, wantPaper, err)
		}
	}
	if papers, err := store.ListPapers(ctx, topicID); err != nil || len(papers) != len(records) {
		t.Errorf("ListPapers after Migrate = %d papers, %v; want %d, nil", len(papers), err, len(records))
	}
}
