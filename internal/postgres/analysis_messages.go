package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/analysis/conversation"
	"github.com/metacensus/service-api-standard/internal/worker"
)

var _ conversation.Store = (*Analyses)(nil)

func (a *Analyses) SendAnalysisMessage(ctx context.Context, record *v1.AnalysisMessage) (v1.AnalysisSandbox_Kind, error) {
	const op = "SendAnalysisMessage"
	var sandbox v1.AnalysisSandbox_Kind
	err := fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		latest, err := lockSpec(ctx, tx, record.GetTopicId(), record.GetAnalysisSpecId())
		if err != nil {
			return err
		}
		var opened bool
		sandbox, opened, err = sessionOf(ctx, tx, record.GetAnalysisSpecId())
		switch {
		case err != nil:
			return err
		case opened:
			return appendMessage(ctx, tx, record)
		}
		var doc []byte
		if err := tx.QueryRow(ctx, `SELECT record FROM analysis_spec_revisions WHERE spec_id = $1 AND revision = $2`,
			record.GetAnalysisSpecId(), latest).Scan(&doc); err != nil {
			return err
		}
		spec := &v1.AnalysisSpec{}
		if err := decode(doc, spec); err != nil {
			return err
		}
		sandbox = spec.GetSandbox()
		if sandbox == v1.AnalysisSandbox_Unspecified {
			return conversation.SandboxRequired
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis_sessions (spec_id, sandbox) VALUES ($1, $2)`,
			record.GetAnalysisSpecId(), int32(sandbox)); err != nil {
			return err
		}
		return appendMessage(ctx, tx, record)
	}))
	if err != nil {
		return v1.AnalysisSandbox_Unspecified, err
	}
	return sandbox, nil
}

func (a *Analyses) ReplyAnalysisMessage(ctx context.Context, record *v1.AnalysisMessage) error {
	const op = "ReplyAnalysisMessage"
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		latest, err := lockSpec(ctx, tx, record.GetTopicId(), record.GetAnalysisSpecId())
		if err != nil {
			return err
		}
		sandbox, opened, err := sessionOf(ctx, tx, record.GetAnalysisSpecId())
		switch {
		case err != nil:
			return err
		case !opened:
			return store.NotRunner
		}
		if p := record.GetProposal(); p != nil {
			switch {
			case p.GetBaseRevision() != latest:
				return store.StaleRevision
			case p.GetSandbox() != sandbox:
				return conversation.SandboxChanged
			}
		}
		return appendMessage(ctx, tx, record)
	}))
}

func (a *Analyses) ListAnalysisMessages(ctx context.Context, topicID, specID string, after uint32) ([]*v1.AnalysisMessage, error) {
	const op = "ListAnalysisMessages"
	var held bool
	if err := a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis_specs WHERE topic_id = $1 AND id = $2)`, topicID, specID).Scan(&held); err != nil {
		return nil, fail(op, err)
	}
	if !held {
		return nil, store.NotFound
	}
	return many(ctx, a.pool, op, func() *v1.AnalysisMessage { return &v1.AnalysisMessage{} },
		`SELECT record FROM analysis_messages WHERE spec_id = $1 AND seq > $2 ORDER BY seq`, specID, int64(after))
}

func (a *Analyses) HoldsCell(ctx context.Context, topicID, runID string, cell *v1.AnalysisCell) (bool, error) {
	var held bool
	err := a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r
		JOIN run_results res ON res.run_id = r.id,
		jsonb_array_elements(res.record->'rows') AS row, jsonb_array_elements(row->'cells') AS c
		WHERE r.topic_id = $1 AND r.id = $2 AND row->>'key' = $3 AND c->>'field' = $4)`,
		topicID, runID, cell.GetRowId(), cell.GetField()).Scan(&held)
	return held, fail("HoldsCell", err)
}

// sessionOf is the sandbox the spec's session opened in, and whether one has.
func sessionOf(ctx context.Context, tx pgx.Tx, specID string) (v1.AnalysisSandbox_Kind, bool, error) {
	var sandbox int32
	err := tx.QueryRow(ctx, `SELECT sandbox FROM analysis_sessions WHERE spec_id = $1`, specID).Scan(&sandbox)
	if errors.Is(err, pgx.ErrNoRows) {
		return v1.AnalysisSandbox_Unspecified, false, nil
	}
	return v1.AnalysisSandbox_Kind(sandbox), err == nil, err
}

// appendMessage stores record as its spec's next message, setting its seq; the
// caller holds the spec's lock.
func appendMessage(ctx context.Context, tx pgx.Tx, record *v1.AnalysisMessage) error {
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(seq), 0) + 1 FROM analysis_messages WHERE spec_id = $1`, record.GetAnalysisSpecId()).Scan(&record.Seq); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO analysis_messages (spec_id, seq, record) VALUES ($1, $2, $3)`, record.GetAnalysisSpecId(), record.GetSeq(), doc)
	return err
}

// Reaches is worker.Scope's: whether a spec's session or an Analysis bound to
// reach.Identity reaches what reach names, as worker.Reach says.
func (a *Analyses) Reaches(ctx context.Context, reach worker.Reach) (bool, error) {
	var reaches bool
	err := a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis_specs s JOIN analysis_sessions ss ON ss.spec_id = s.id
		WHERE s.topic_id = $1 AND (
			($2 <> '' AND s.id = $2)
			OR ($3 <> '' AND EXISTS (SELECT 1 FROM analyses an WHERE an.id = $3 AND an.spec_id = s.id))
			OR ($4 <> '' AND EXISTS (SELECT 1 FROM analysis_spec_revisions r WHERE r.spec_id = s.id AND r.record->'selection'->>'runId' = $4))))
		OR EXISTS (SELECT 1 FROM analyses an
		JOIN analysis_spec_revisions r ON r.spec_id = an.spec_id AND r.revision = an.spec_revision
		WHERE an.topic_id = $1 AND an.runner = $5 AND (an.running OR ($7 AND an.id = $3)) AND (
			($2 <> '' AND an.spec_id = $2 AND an.spec_revision = $6)
			OR ($3 <> '' AND an.id = $3)
			OR ($4 <> '' AND r.record->'selection'->>'runId' = $4)))`,
		reach.TopicID, reach.SpecID, reach.AnalysisID, reach.RunID, reach.Identity, int64(reach.Revision), reach.Finished).Scan(&reaches)
	return reaches, fail("Reaches", err)
}
