package postgres

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/metacensus/service-api-standard/internal/worker"
)

func (a *Analyses) SendAnalysisChatMessage(ctx context.Context, record *v1.AnalysisChatMessage) error {
	const op = "SendAnalysisChatMessage"
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		latest, err := lockSpec(ctx, tx, record.GetTopicId(), record.GetAnalysisSpecId())
		if err != nil {
			return err
		}
		_, opened, err := sessionOf(ctx, tx, record.GetAnalysisSpecId())
		switch {
		case err != nil:
			return err
		case opened:
			return appendAndRead(ctx, tx, record)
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
		sandbox := spec.GetSandbox()
		if sandbox == v1.AnalysisSandbox_Unspecified {
			return store.SandboxRequired
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis_sessions (spec_id, sandbox) VALUES ($1, $2)`,
			record.GetAnalysisSpecId(), int32(sandbox)); err != nil {
			return err
		}
		return appendAndRead(ctx, tx, record)
	}))
}

func (a *Analyses) ReplyAnalysisChatMessage(ctx context.Context, record *v1.AnalysisChatMessage) error {
	const op = "ReplyAnalysisChatMessage"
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
		if err := checkReplyTo(ctx, tx, `analysis_messages WHERE spec_id = $1`, record.GetInReplyTo(), record.GetAnalysisSpecId()); err != nil {
			return err
		}
		if p := record.GetProposal(); p != nil {
			switch {
			case p.GetBaseRevision() != latest:
				return store.StaleRevision
			case p.GetSandbox() != sandbox:
				return store.SandboxChanged
			}
		}
		if err := appendMessage(ctx, tx, record); err != nil {
			return err
		}
		answered, err := answered(ctx, tx, record.GetAnalysisSpecId())
		if err != nil || !answered {
			return err
		}
		return setSession(ctx, tx, record.GetAnalysisSpecId(), v1.AnalysisSession_Idle, record.GetRecorded())
	}))
}

// appendAndRead stores a member's message and sets the session Reading since
// its recorded, unless it already reads; the caller holds the spec's lock.
func appendAndRead(ctx context.Context, tx pgx.Tx, record *v1.AnalysisChatMessage) error {
	if err := appendMessage(ctx, tx, record); err != nil {
		return err
	}
	state, _, err := sessionState(ctx, tx, record.GetAnalysisSpecId())
	if err != nil || state == v1.AnalysisSession_Reading {
		return err
	}
	return setSession(ctx, tx, record.GetAnalysisSpecId(), v1.AnalysisSession_Reading, record.GetRecorded())
}

// answered reports whether every member message of the spec has the agent's
// reply; the caller holds the spec's lock.
func answered(ctx context.Context, tx pgx.Tx, specID string) (bool, error) {
	var open bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis_messages m WHERE m.spec_id = $1 AND m.record->>'role' = 'Member'
		AND NOT EXISTS (SELECT 1 FROM analysis_messages r WHERE r.spec_id = m.spec_id AND (r.record->>'inReplyTo')::bigint = m.seq))`, specID).Scan(&open)
	return !open, err
}

// sessionState is the state and since the spec's session stores, Unspecified
// with since unset where it has none.
func sessionState(ctx context.Context, q queryer, specID string) (v1.AnalysisSession_State, *timestamppb.Timestamp, error) {
	var doc []byte
	err := q.QueryRow(ctx, `SELECT state FROM analysis_sessions WHERE spec_id = $1`, specID).Scan(&doc)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && doc == nil) {
		return v1.AnalysisSession_Unspecified, nil, nil
	}
	if err != nil {
		return v1.AnalysisSession_Unspecified, nil, err
	}
	session := &v1.AnalysisSession{}
	if err := decode(doc, session); err != nil {
		return v1.AnalysisSession_Unspecified, nil, err
	}
	return session.GetState(), session.GetSince(), nil
}

// setSession stores the spec's session state since at; the session exists and
// the caller holds the spec's lock.
func setSession(ctx context.Context, tx pgx.Tx, specID string, state v1.AnalysisSession_State, since *timestamppb.Timestamp) error {
	doc, err := contract.Marshal(&v1.AnalysisSession{State: state, Since: since})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE analysis_sessions SET state = $2 WHERE spec_id = $1`, specID, doc)
	return err
}

func (a *Analyses) GetAnalysisSession(ctx context.Context, topicID, specID string) (*v1.AnalysisSession, error) {
	const op = "GetAnalysisSession"
	var held bool
	if err := a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis_specs WHERE topic_id = $1 AND id = $2)`, topicID, specID).Scan(&held); err != nil {
		return nil, fail(op, err)
	}
	if !held {
		return nil, store.NotFound
	}
	state, since, err := sessionState(ctx, a.pool, specID)
	if err != nil {
		return nil, fail(op, err)
	}
	out := &v1.AnalysisSession{TopicId: topicID, AnalysisSpecId: specID, State: v1.AnalysisSession_Idle}
	if state != v1.AnalysisSession_Unspecified {
		out.State, out.Since = state, since
	}
	return out, nil
}

func (a *Analyses) FailAnalysisSession(ctx context.Context, topicID, specID string, at time.Time) error {
	const op = "FailAnalysisSession"
	return fail(op, pgx.BeginTxFunc(ctx, a.pool, writeTx, func(tx pgx.Tx) error {
		if _, err := lockSpec(ctx, tx, topicID, specID); err != nil {
			return err
		}
		done, err := answered(ctx, tx, specID)
		if err != nil || done {
			return err
		}
		state, _, err := sessionState(ctx, tx, specID)
		if err != nil || state == v1.AnalysisSession_Failed {
			return err
		}
		return setSession(ctx, tx, specID, v1.AnalysisSession_Failed, timestamppb.New(at))
	}))
}

// checkReplyTo refuses a reply whose in_reply_to is no member message of the
// conversation the from clause selects, or that already holds the agent's
// reply. from is a constant SQL fragment ending in a WHERE clause over args, and
// the caller holds the conversation's lock.
func checkReplyTo(ctx context.Context, tx pgx.Tx, from string, inReplyTo uint32, args ...any) error {
	var member, replied bool
	err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM `+from+` AND seq = $`+strconv.Itoa(len(args)+1)+` AND record->>'role' = 'Member'),
		EXISTS (SELECT 1 FROM `+from+` AND (record->>'inReplyTo')::bigint = $`+strconv.Itoa(len(args)+1)+`)`,
		append(args, int64(inReplyTo))...).Scan(&member, &replied)
	switch {
	case err != nil:
		return err
	case !member:
		return store.InvalidContent
	case replied:
		return store.AlreadyExists
	}
	return nil
}

func (a *Analyses) ListAnalysisChatMessages(ctx context.Context, topicID, specID string, after uint32) ([]*v1.AnalysisChatMessage, error) {
	const op = "ListAnalysisChatMessages"
	var held bool
	if err := a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis_specs WHERE topic_id = $1 AND id = $2)`, topicID, specID).Scan(&held); err != nil {
		return nil, fail(op, err)
	}
	if !held {
		return nil, store.NotFound
	}
	return many(ctx, a.pool, op, func() *v1.AnalysisChatMessage { return &v1.AnalysisChatMessage{} },
		`SELECT record FROM analysis_messages WHERE spec_id = $1 AND seq > $2 ORDER BY seq`, specID, int64(after))
}

// AnalysisSessionSandbox is the sandbox the spec's session opened in, or
// Unspecified when it has none.
func (a *Analyses) AnalysisSessionSandbox(ctx context.Context, topicID, specID string) (v1.AnalysisSandbox_Kind, error) {
	const op = "AnalysisSessionSandbox"
	var sandbox *int32
	err := a.pool.QueryRow(ctx, `SELECT (SELECT sandbox FROM analysis_sessions WHERE spec_id = s.id) FROM analysis_specs s WHERE s.topic_id = $1 AND s.id = $2`,
		topicID, specID).Scan(&sandbox)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return v1.AnalysisSandbox_Unspecified, store.NotFound
	case err != nil:
		return v1.AnalysisSandbox_Unspecified, fail(op, err)
	case sandbox == nil:
		return v1.AnalysisSandbox_Unspecified, nil
	}
	return v1.AnalysisSandbox_Kind(*sandbox), nil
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
func appendMessage(ctx context.Context, tx pgx.Tx, record *v1.AnalysisChatMessage) error {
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
