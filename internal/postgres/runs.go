package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
)

// Runs is store.Runs over Postgres: a table per record, each row written once
// but a run's, which CompleteRun writes again when it stores the run's seal.
type Runs struct {
	pool *pgxpool.Pool
}

var _ store.Runs = (*Runs)(nil)

// NewRuns returns a Runs over pool; Migrate must already have run.
func NewRuns(pool *pgxpool.Pool) *Runs { return &Runs{pool: pool} }

func (r *Runs) CreateRun(ctx context.Context, record *v1.Run) error {
	const op = "CreateRun"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO runs (id, topic_id, record) VALUES ($1, $2, $3)`, record.GetId(), record.GetTopicId(), doc)
	return fail(op, err)
}

func (r *Runs) GetRun(ctx context.Context, topicID, runID string) (*v1.Run, error) {
	return one(ctx, r.pool, "GetRun", &v1.Run{}, `SELECT record FROM runs WHERE id = $1 AND topic_id = $2`, runID, topicID)
}

func (r *Runs) ListRuns(ctx context.Context, topicID string) ([]*v1.Run, error) {
	return many(ctx, r.pool, "ListRuns", func() *v1.Run { return &v1.Run{} }, `SELECT record FROM runs WHERE topic_id = $1 ORDER BY seq`, topicID)
}

// HoldsCell reports whether a result of the topic's run holds a row keyed
// cell's row_id with a cell of its field; false for a run the topic does not
// hold.
func (r *Runs) HoldsCell(ctx context.Context, topicID, runID string, cell *v1.AnalysisCell) (bool, error) {
	var held bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r
		JOIN run_results res ON res.run_id = r.id,
		jsonb_array_elements(res.record->'rows') AS row, jsonb_array_elements(row->'cells') AS c
		WHERE r.topic_id = $1 AND r.id = $2 AND row->>'key' = $3 AND c->>'field' = $4)`,
		topicID, runID, cell.GetRowId(), cell.GetField()).Scan(&held)
	return held, fail("HoldsCell", err)
}

func (r *Runs) CreateResult(ctx context.Context, record *v1.Result) error {
	return r.write(ctx, "CreateResult", record.GetTopicId(), record.GetRunId(), record,
		`INSERT INTO run_results (id, run_id, paper_id, record) VALUES ($1, $2, $3, $4)`, record.GetId(), record.GetRunId(), record.GetPaperId())
}

func (r *Runs) GetResult(ctx context.Context, topicID, runID, resultID string) (*v1.Result, error) {
	return one(ctx, r.pool, "GetResult", &v1.Result{}, `SELECT x.record FROM run_results x JOIN runs ON runs.id = x.run_id
		WHERE x.id = $1 AND x.run_id = $2 AND runs.topic_id = $3`, resultID, runID, topicID)
}

func (r *Runs) ListResults(ctx context.Context, topicID, runID, paperID string) ([]*v1.Result, error) {
	return many(ctx, r.pool, "ListResults", func() *v1.Result { return &v1.Result{} }, `SELECT x.record FROM run_results x JOIN runs ON runs.id = x.run_id
		WHERE x.run_id = $1 AND runs.topic_id = $2 AND ($3 = '' OR x.paper_id = $3) ORDER BY x.seq`, runID, topicID, paperID)
}

// ListResultSummaries builds each summary in the query, counting a result's
// rows with jsonb_array_length and never returning them; id and paper_id come
// from their columns, so the record is read for three fields only.
func (r *Runs) ListResultSummaries(ctx context.Context, topicID, runID, paperID string) ([]*v1.ResultSummary, error) {
	return many(ctx, r.pool, "ListResultSummaries", func() *v1.ResultSummary { return &v1.ResultSummary{} },
		`SELECT jsonb_strip_nulls(jsonb_build_object('id', x.id, 'recorded', x.record->'recorded', 'paperId', x.paper_id,
			'schemaVersion', x.record->'schemaVersion', 'rows', jsonb_array_length(COALESCE(x.record->'rows', '[]'::jsonb))))
		FROM run_results x JOIN runs ON runs.id = x.run_id
		WHERE x.run_id = $1 AND runs.topic_id = $2 AND ($3 = '' OR x.paper_id = $3) ORDER BY x.seq`, runID, topicID, paperID)
}

func (r *Runs) CreateVocabulary(ctx context.Context, record *v1.Vocabulary) error {
	return r.write(ctx, "CreateVocabulary", record.GetTopicId(), record.GetRunId(), record,
		`INSERT INTO run_vocabularies (id, run_id, name, record) VALUES ($1, $2, $3, $4)`, record.GetId(), record.GetRunId(), record.GetName())
}

func (r *Runs) ListVocabularies(ctx context.Context, topicID, runID, name string) ([]*v1.Vocabulary, error) {
	return many(ctx, r.pool, "ListVocabularies", func() *v1.Vocabulary { return &v1.Vocabulary{} }, `SELECT x.record FROM run_vocabularies x JOIN runs ON runs.id = x.run_id
		WHERE x.run_id = $1 AND runs.topic_id = $2 AND ($3 = '' OR x.name = $3) ORDER BY x.seq`, runID, topicID, name)
}

func (r *Runs) CreateReviewSet(ctx context.Context, record *v1.ReviewSet) error {
	if record.GetPaperId() == "" {
		return fail("CreateReviewSet", fmt.Errorf("%w: a review set names its paper; the run-wide set completes the run through CompleteRun", store.InvalidContent))
	}
	return r.write(ctx, "CreateReviewSet", record.GetTopicId(), record.GetRunId(), record,
		`INSERT INTO run_review_sets (id, run_id, paper_id, record) VALUES ($1, $2, $3, $4)`, record.GetId(), record.GetRunId(), record.GetPaperId())
}

// CompleteRun inserts the run-wide review set and stores seal in the run's
// record, in one transaction that holds the run's row. The seal must commit
// to exactly the run's records and this set (store.CheckSeal), which a write
// that landed after the caller read them breaks.
func (r *Runs) CompleteRun(ctx context.Context, set *v1.ReviewSet, seal *v1.Seal) error {
	const op = "CompleteRun"
	if set.GetPaperId() != "" {
		return fail(op, fmt.Errorf("%w: the run-wide review set names no paper", store.InvalidContent))
	}
	setDoc, err := contract.Marshal(set)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, r.pool, writeTx, func(tx pgx.Tx) error {
		// Locked before anything is read, so no write to the run lands between the reads and the insert.
		var doc []byte
		if err := tx.QueryRow(ctx, `SELECT record FROM runs WHERE id = $1 AND topic_id = $2 FOR UPDATE`, set.GetRunId(), set.GetTopicId()).Scan(&doc); err != nil {
			return err
		}
		run := &v1.Run{}
		if err := decode(doc, run); err != nil {
			return err
		}
		var complete bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_review_sets WHERE run_id = $1 AND paper_id = '')`, set.GetRunId()).Scan(&complete); err != nil {
			return err
		}
		if complete {
			return store.Finished
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_review_sets WHERE id = $1)`, set.GetId()).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return store.AlreadyExists
		}
		results, err := many(ctx, tx, op, func() *v1.Result { return &v1.Result{} }, `SELECT record FROM run_results WHERE run_id = $1 ORDER BY seq`, set.GetRunId())
		if err != nil {
			return err
		}
		vocabularies, err := many(ctx, tx, op, func() *v1.Vocabulary { return &v1.Vocabulary{} }, `SELECT record FROM run_vocabularies WHERE run_id = $1 ORDER BY seq`, set.GetRunId())
		if err != nil {
			return err
		}
		sets, err := many(ctx, tx, op, func() *v1.ReviewSet { return &v1.ReviewSet{} }, `SELECT record FROM run_review_sets WHERE run_id = $1 ORDER BY seq`, set.GetRunId())
		if err != nil {
			return err
		}
		if err := store.CheckSeal(seal, run, results, vocabularies, append(sets, set)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO run_review_sets (id, run_id, paper_id, record) VALUES ($1, $2, '', $3)`, set.GetId(), set.GetRunId(), setDoc); err != nil {
			return err
		}
		run.Seal = seal
		sealed, err := contract.Marshal(run)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE runs SET record = $1 WHERE id = $2`, sealed, set.GetRunId())
		return err
	}))
}

func (r *Runs) ListReviewSets(ctx context.Context, topicID, runID, paperID string) ([]*v1.ReviewSet, error) {
	return many(ctx, r.pool, "ListReviewSets", func() *v1.ReviewSet { return &v1.ReviewSet{} }, `SELECT x.record FROM run_review_sets x JOIN runs ON runs.id = x.run_id
		WHERE x.run_id = $1 AND runs.topic_id = $2 AND ($3 = '' OR x.paper_id = $3) ORDER BY x.seq`, runID, topicID, paperID)
}

func (r *Runs) CreateJudgment(ctx context.Context, record *v1.Judgment) error {
	const op = "CreateJudgment"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	tag, err := r.pool.Exec(ctx, `INSERT INTO run_judgments (id, run_id, user_id, item_key, record)
		SELECT $1, $2, $3, $4, $5 WHERE EXISTS (SELECT 1 FROM runs WHERE id = $2 AND topic_id = $6)`,
		record.GetId(), record.GetRunId(), record.GetUserId(), record.GetItemKey(), doc, record.GetTopicId())
	if err != nil {
		return fail(op, err)
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound
	}
	return nil
}

func (r *Runs) ListJudgments(ctx context.Context, topicID, runID, userID, itemKey string) ([]*v1.Judgment, error) {
	return many(ctx, r.pool, "ListJudgments", func() *v1.Judgment { return &v1.Judgment{} }, `SELECT x.record FROM run_judgments x JOIN runs ON runs.id = x.run_id
		WHERE x.run_id = $1 AND runs.topic_id = $2 AND ($3 = '' OR x.user_id = $3) AND ($4 = '' OR x.item_key = $4) ORDER BY x.seq`,
		runID, topicID, userID, itemKey)
}

func (r *Runs) GetApprovedRun(ctx context.Context, topicID, runID string, revision uint32) (*v1.ApprovedRun, error) {
	const op = "GetApprovedRun"
	var held bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1 AND topic_id = $2)`, runID, topicID).Scan(&held); err != nil {
		return nil, fail(op, err)
	}
	if !held {
		return nil, store.NotFound
	}
	if revision == 0 {
		latest, err := one(ctx, r.pool, op, &v1.ApprovedRun{}, `SELECT record FROM approved_runs WHERE run_id = $1 ORDER BY revision DESC LIMIT 1`, runID)
		if store.KindOf(err) == store.NotFound {
			return &v1.ApprovedRun{TopicId: topicID, RunId: runID}, nil
		}
		return latest, err
	}
	return one(ctx, r.pool, op, &v1.ApprovedRun{}, `SELECT record FROM approved_runs WHERE run_id = $1 AND revision = $2`, runID, int64(revision))
}

// UpdateApprovedRun checks the revision and stores the next one in one
// transaction that holds the run's row, so saves of one run take turns.
func (r *Runs) UpdateApprovedRun(ctx context.Context, record *v1.ApprovedRun, expectedRevision uint32) error {
	const op = "UpdateApprovedRun"
	return fail(op, pgx.BeginTxFunc(ctx, r.pool, writeTx, func(tx pgx.Tx) error {
		if err := lockRun(ctx, tx, record.GetTopicId(), record.GetRunId()); err != nil {
			return err
		}
		var complete bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_review_sets WHERE run_id = $1 AND paper_id = '')`, record.GetRunId()).Scan(&complete); err != nil {
			return err
		}
		if !complete {
			return store.Incomplete
		}
		latest, err := latestApproved(ctx, tx, record.GetRunId())
		if err != nil {
			return err
		}
		if latest != expectedRevision {
			return store.StaleRevision
		}
		next := proto.Clone(record).(*v1.ApprovedRun)
		next.Revision = expectedRevision + 1
		doc, err := contract.Marshal(next)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO approved_runs (run_id, revision, record) VALUES ($1, $2, $3)`, next.GetRunId(), int64(next.GetRevision()), doc); err != nil {
			return err
		}
		record.Revision = next.GetRevision()
		return nil
	}))
}

// lockRun locks the topic's run row until the transaction ends; NotFound if
// the topic holds no such run.
func lockRun(ctx context.Context, tx pgx.Tx, topicID, runID string) error {
	var id string
	return tx.QueryRow(ctx, `SELECT id FROM runs WHERE id = $1 AND topic_id = $2 FOR UPDATE`, runID, topicID).Scan(&id)
}

// latestApproved is the run's latest approved revision, 0 when none is saved.
func latestApproved(ctx context.Context, tx pgx.Tx, runID string) (uint32, error) {
	var latest uint32
	err := tx.QueryRow(ctx, `SELECT COALESCE(max(revision), 0) FROM approved_runs WHERE run_id = $1`, runID).Scan(&latest)
	return latest, err
}

// write inserts record under its run in one transaction that holds the run's
// row, so the writes of one run take turns and none lands once the run is
// complete. insert takes args, then record's document last. NotFound if the
// topic holds no such run; Finished if it holds its run-wide review set.
func (r *Runs) write(ctx context.Context, op, topicID, runID string, record proto.Message, insert string, args ...any) error {
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, r.pool, writeTx, func(tx pgx.Tx) error {
		// The lock and the check are two statements: under Read Committed the
		// check's snapshot is taken after the lock is granted, so it sees a
		// run-wide set the writer before it committed.
		if err := lockRun(ctx, tx, topicID, runID); err != nil {
			return err
		}
		var complete bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_review_sets WHERE run_id = $1 AND paper_id = '')`, runID).Scan(&complete); err != nil {
			return err
		}
		if complete {
			return store.Finished
		}
		_, err := tx.Exec(ctx, insert, append(args, doc)...)
		return err
	}))
}

// CreatePaperFilter stores a filter's first revision; the unique index on a
// filter's id across topics answers AlreadyExists.
func (r *Runs) CreatePaperFilter(ctx context.Context, record *v1.PaperFilter) error {
	const op = "CreatePaperFilter"
	if _, err := store.ParseID(store.PaperFilterID, record.GetId()); err != nil {
		return err
	}
	if record.GetRevision() != 1 {
		return store.InvalidContent
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO paper_filter_revisions (topic_id, id, revision, record) VALUES ($1, $2, 1, $3)`,
		record.GetTopicId(), record.GetId(), doc)
	return fail(op, err)
}

// UpdatePaperFilter checks the revision and stores the next one in one
// transaction that holds the filter's first row, so saves of one filter take
// turns.
func (r *Runs) UpdatePaperFilter(ctx context.Context, record *v1.PaperFilter) error {
	const op = "UpdatePaperFilter"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, r.pool, writeTx, func(tx pgx.Tx) error {
		var first int64
		if err := tx.QueryRow(ctx, `SELECT revision FROM paper_filter_revisions WHERE topic_id = $1 AND id = $2 AND revision = 1 FOR UPDATE`,
			record.GetTopicId(), record.GetId()).Scan(&first); err != nil {
			return err
		}
		var latest int64
		if err := tx.QueryRow(ctx, `SELECT max(revision) FROM paper_filter_revisions WHERE topic_id = $1 AND id = $2`,
			record.GetTopicId(), record.GetId()).Scan(&latest); err != nil {
			return err
		}
		if int64(record.GetRevision()) != latest+1 {
			return store.StaleRevision
		}
		_, err := tx.Exec(ctx, `INSERT INTO paper_filter_revisions (topic_id, id, revision, record) VALUES ($1, $2, $3, $4)`,
			record.GetTopicId(), record.GetId(), int64(record.GetRevision()), doc)
		return err
	}))
}

func (r *Runs) GetPaperFilter(ctx context.Context, topicID, paperFilterID string, revision uint32) (*v1.PaperFilter, error) {
	return one(ctx, r.pool, "GetPaperFilter", &v1.PaperFilter{}, `SELECT record FROM paper_filter_revisions
		WHERE topic_id = $1 AND id = $2 AND ($3::bigint = 0 OR revision = $3::bigint) ORDER BY revision DESC LIMIT 1`,
		topicID, paperFilterID, int64(revision))
}

func (r *Runs) ListPaperFilters(ctx context.Context, topicID string) ([]*v1.PaperFilter, error) {
	return many(ctx, r.pool, "ListPaperFilters", func() *v1.PaperFilter { return &v1.PaperFilter{} },
		`SELECT l.record FROM paper_filter_revisions f
		JOIN paper_filter_revisions l ON l.topic_id = f.topic_id AND l.id = f.id
			AND l.revision = (SELECT max(revision) FROM paper_filter_revisions m WHERE m.topic_id = f.topic_id AND m.id = f.id)
		WHERE f.topic_id = $1 AND f.revision = 1 ORDER BY f.seq`, topicID)
}
