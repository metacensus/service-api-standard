package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"

	"github.com/metacensus/service-api-standard/internal/analysis/conversation"
)

// Analyses is store.Analyses over Postgres. CreateAnalysis takes no lock: its
// foreign keys hold, and no revision or confirmation is ever removed.
type Analyses struct {
	pool *pgxpool.Pool
}

var _ store.Analyses = (*Analyses)(nil)

// NewAnalyses returns an Analyses over pool; Migrate must already have run.
func NewAnalyses(pool *pgxpool.Pool) *Analyses { return &Analyses{pool: pool} }

func (a *Analyses) CreateAnalysisSpec(ctx context.Context, record *v1.AnalysisSpec) error {
	const op = "CreateAnalysisSpec"
	if _, err := store.ParseID(store.AnalysisSpecID, record.GetId()); err != nil {
		return err
	}
	if record.GetRevision() != 1 {
		return store.InvalidContent
	}
	doc, err := revisionDoc(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO analysis_specs (id, topic_id, latest) VALUES ($1, $2, 1)`, record.GetId(), record.GetTopicId()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO analysis_spec_revisions (spec_id, revision, record) VALUES ($1, 1, $2)`, record.GetId(), doc)
		return err
	}))
}

func (a *Analyses) UpdateAnalysisSpec(ctx context.Context, record *v1.AnalysisSpec) error {
	const op = "UpdateAnalysisSpec"
	doc, err := revisionDoc(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		latest, err := lockSpec(ctx, tx, record.GetTopicId(), record.GetId())
		if err != nil {
			return err
		}
		if record.GetRevision() != latest+1 {
			return store.StaleRevision
		}
		sandbox, opened, err := sessionOf(ctx, tx, record.GetId())
		switch {
		case err != nil:
			return err
		case opened && record.GetSandbox() != sandbox:
			return conversation.SandboxChanged
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis_spec_revisions (spec_id, revision, record) VALUES ($1, $2, $3)`, record.GetId(), record.GetRevision(), doc); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE analysis_specs SET latest = $2 WHERE id = $1`, record.GetId(), record.GetRevision())
		return err
	}))
}

func (a *Analyses) GetAnalysisSpec(ctx context.Context, topicID, specID string, revision uint32) (*v1.AnalysisSpec, error) {
	out, err := specsOf(ctx, a.pool, "GetAnalysisSpec", topicID, specID, revision)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, store.NotFound
	}
	return out[0], nil
}

func (a *Analyses) ListAnalysisSpecs(ctx context.Context, topicID string) ([]*v1.AnalysisSpec, error) {
	return specsOf(ctx, a.pool, "ListAnalysisSpecs", topicID, "", 0)
}

func (a *Analyses) SetAnalysisConfirmation(ctx context.Context, record *v1.AnalysisConfirmation) error {
	const op = "SetAnalysisConfirmation"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		latest, err := lockSpec(ctx, tx, record.GetTopicId(), record.GetAnalysisSpecId())
		if err != nil {
			return err
		}
		if record.GetRevision() != latest {
			return store.StaleRevision
		}
		_, err = tx.Exec(ctx, `INSERT INTO analysis_confirmations (spec_id, revision, record) VALUES ($1, $2, $3)
			ON CONFLICT (spec_id, revision) DO UPDATE SET record = EXCLUDED.record`,
			record.GetAnalysisSpecId(), record.GetRevision(), doc)
		return err
	}))
}

func (a *Analyses) CreateAnalysis(ctx context.Context, record *v1.Analysis, runnerID string) error {
	const op = "CreateAnalysis"
	if _, err := store.ParseID(store.AnalysisID, record.GetId()); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		var latest uint32
		var confirmed bool
		err := tx.QueryRow(ctx, `SELECT s.latest, EXISTS (SELECT 1 FROM analysis_confirmations c WHERE c.spec_id = s.id AND c.revision = $3)
			FROM analysis_specs s WHERE s.topic_id = $1 AND s.id = $2`,
			record.GetTopicId(), record.GetAnalysisSpecId(), record.GetSpecRevision()).Scan(&latest, &confirmed)
		switch {
		case err != nil:
			return err
		case record.GetSpecRevision() == 0 || record.GetSpecRevision() > latest:
			return store.NotFound
		case !confirmed:
			return store.Unconfirmed
		}
		_, err = tx.Exec(ctx, `INSERT INTO analyses (id, topic_id, spec_id, spec_revision, runner, running, record) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			record.GetId(), record.GetTopicId(), record.GetAnalysisSpecId(), record.GetSpecRevision(), runnerID, record.GetStatus() == v1.Analysis_Running, doc)
		return err
	}))
}

func (a *Analyses) GetAnalysis(ctx context.Context, topicID, analysisID string) (*v1.Analysis, error) {
	return one(ctx, a.pool, "GetAnalysis", &v1.Analysis{}, `SELECT record FROM analyses WHERE topic_id = $1 AND id = $2`, topicID, analysisID)
}

func (a *Analyses) AnalysisRunner(ctx context.Context, topicID, analysisID string) (string, error) {
	var runner string
	err := a.pool.QueryRow(ctx, `SELECT runner FROM analyses WHERE topic_id = $1 AND id = $2`, topicID, analysisID).Scan(&runner)
	return runner, fail("AnalysisRunner", err)
}

func (a *Analyses) ListAnalyses(ctx context.Context, topicID string) ([]*v1.Analysis, error) {
	return many(ctx, a.pool, "ListAnalyses", func() *v1.Analysis { return &v1.Analysis{} },
		`SELECT record FROM analyses WHERE topic_id = $1 ORDER BY seq`, topicID)
}

// ListRunningAnalyses returns, across topics, at most limit Analyses still
// Running whose record was recorded before cutoff, with ids after afterID, in
// id order.
func (a *Analyses) ListRunningAnalyses(ctx context.Context, cutoff time.Time, afterID string, limit int) ([]*v1.Analysis, error) {
	return many(ctx, a.pool, "ListRunningAnalyses", func() *v1.Analysis { return &v1.Analysis{} },
		`SELECT record FROM analyses WHERE running AND (record->>'recorded')::timestamptz < $1 AND id > $2 ORDER BY id LIMIT $3`,
		cutoff, afterID, limit)
}

func (a *Analyses) UpdateAnalysis(ctx context.Context, callerID string, record *v1.Analysis) error {
	const op = "UpdateAnalysis"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		var runner string
		var running bool
		err := tx.QueryRow(ctx, `SELECT runner, running FROM analyses WHERE topic_id = $1 AND id = $2 FOR UPDATE`,
			record.GetTopicId(), record.GetId()).Scan(&runner, &running)
		switch {
		case err != nil:
			return err
		case callerID != runner:
			return store.NotRunner
		case !running:
			return store.Finished
		}
		_, err = tx.Exec(ctx, `UPDATE analyses SET running = $2, record = $3 WHERE id = $1`,
			record.GetId(), record.GetStatus() == v1.Analysis_Running, doc)
		return err
	}))
}

// revisionDoc is record without its confirmation, which
// analysis_confirmations holds.
func revisionDoc(record *v1.AnalysisSpec) ([]byte, error) {
	stored := proto.Clone(record).(*v1.AnalysisSpec)
	stored.Confirmation = nil
	return contract.Marshal(stored)
}

// lockSpec returns the latest revision of the spec it locks.
func lockSpec(ctx context.Context, tx pgx.Tx, topicID, specID string) (uint32, error) {
	var latest uint32
	err := tx.QueryRow(ctx, `SELECT latest FROM analysis_specs WHERE topic_id = $1 AND id = $2 FOR UPDATE`, topicID, specID).Scan(&latest)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, store.NotFound
	}
	return latest, err
}

// specsOf returns a topic's specs, or its one spec when specID is set, each
// at revision or at its latest when revision is 0, in creation order.
func specsOf(ctx context.Context, db queryer, op, topicID, specID string, revision uint32) ([]*v1.AnalysisSpec, error) {
	rows, err := db.Query(ctx, `SELECT r.record, c.record FROM analysis_specs s
		JOIN analysis_spec_revisions r ON r.spec_id = s.id
			AND r.revision = CASE WHEN $3::bigint = 0 THEN s.latest ELSE $3::bigint END
		LEFT JOIN analysis_confirmations c ON c.spec_id = r.spec_id AND c.revision = r.revision
		WHERE s.topic_id = $1 AND ($2 = '' OR s.id = $2) ORDER BY s.seq`, topicID, specID, revision)
	if err != nil {
		return nil, fail(op, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*v1.AnalysisSpec, error) {
		var specJSON, confirmationJSON []byte
		if err := row.Scan(&specJSON, &confirmationJSON); err != nil {
			return nil, err
		}
		spec := &v1.AnalysisSpec{}
		if err := decode(specJSON, spec); err != nil {
			return nil, err
		}
		if confirmationJSON != nil {
			spec.Confirmation = &v1.AnalysisConfirmation{}
			if err := decode(confirmationJSON, spec.Confirmation); err != nil {
				return nil, err
			}
		}
		return spec, nil
	})
	if out == nil && err == nil {
		out = []*v1.AnalysisSpec{}
	}
	return out, fail(op, err)
}
