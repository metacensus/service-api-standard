package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

// RunChats is store.RunChats over Postgres. Each write takes its run's row
// lock, as Runs' writes do, so a reply's check of its proposal's base revision
// and the store of the reply are one step beside a save of the approved
// version, and sends number a conversation without a gap.
type RunChats struct {
	pool *pgxpool.Pool
}

var _ store.RunChats = (*RunChats)(nil)

// NewRunChats returns a RunChats over pool; Migrate must already have run.
func NewRunChats(pool *pgxpool.Pool) *RunChats { return &RunChats{pool: pool} }

func (c *RunChats) SendRunChatMessage(ctx context.Context, record *v1.RunChatMessage) error {
	const op = "SendRunChatMessage"
	return fail(op, pgx.BeginTxFunc(ctx, c.pool, writeTx, func(tx pgx.Tx) error {
		if err := lockRun(ctx, tx, record.GetTopicId(), record.GetRunId()); err != nil {
			return err
		}
		return appendRunMessage(ctx, tx, record)
	}))
}

func (c *RunChats) ReplyRunChatMessage(ctx context.Context, record *v1.RunChatMessage) error {
	const op = "ReplyRunChatMessage"
	return fail(op, pgx.BeginTxFunc(ctx, c.pool, writeTx, func(tx pgx.Tx) error {
		if err := lockRun(ctx, tx, record.GetTopicId(), record.GetRunId()); err != nil {
			return err
		}
		var sent bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_messages WHERE run_id = $1 AND user_id = $2)`,
			record.GetRunId(), record.GetUserId()).Scan(&sent); err != nil {
			return err
		}
		if !sent {
			return store.NotFound
		}
		if err := checkReplyTo(ctx, tx, `run_messages WHERE run_id = $1 AND user_id = $2`, record.GetInReplyTo(), record.GetRunId(), record.GetUserId()); err != nil {
			return err
		}
		if p := record.GetProposal(); p != nil {
			latest, err := latestApproved(ctx, tx, record.GetRunId())
			if err != nil {
				return err
			}
			if p.GetBaseRevision() != latest {
				return store.StaleRevision
			}
		}
		return appendRunMessage(ctx, tx, record)
	}))
}

func (c *RunChats) ListRunChatMessages(ctx context.Context, topicID, runID, userID string, after uint32) ([]*v1.RunChatMessage, error) {
	const op = "ListRunChatMessages"
	var held bool
	if err := c.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1 AND topic_id = $2)`, runID, topicID).Scan(&held); err != nil {
		return nil, fail(op, err)
	}
	if !held {
		return nil, store.NotFound
	}
	return many(ctx, c.pool, op, func() *v1.RunChatMessage { return &v1.RunChatMessage{} },
		`SELECT record FROM run_messages WHERE run_id = $1 AND user_id = $2 AND seq > $3 ORDER BY seq`, runID, userID, int64(after))
}

// appendRunMessage stores record as the next message of its member's
// conversation on its run, setting its seq; the caller holds the run's lock.
func appendRunMessage(ctx context.Context, tx pgx.Tx, record *v1.RunChatMessage) error {
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(seq), 0) + 1 FROM run_messages WHERE run_id = $1 AND user_id = $2`,
		record.GetRunId(), record.GetUserId()).Scan(&record.Seq); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO run_messages (run_id, user_id, seq, record) VALUES ($1, $2, $3, $4)`,
		record.GetRunId(), record.GetUserId(), record.GetSeq(), doc)
	return err
}
