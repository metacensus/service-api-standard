package postgres

import (
	"context"
	"time"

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

// ListUnansweredRunChatMessages is as runchat.Unanswered declares it. A member
// message is unanswered when no later message of its conversation is a member's
// or replies to it. It reads in (recorded, run, member, seq) order from
// run_messages_member_recorded, whose recorded order it follows, so a page
// reads from its cursor's recorded time and sorts only the messages sharing one.
func (c *RunChats) ListUnansweredRunChatMessages(ctx context.Context, from, to time.Time, after *v1.RunChatMessage, limit int) ([]*v1.RunChatMessage, error) {
	start := from
	if after != nil {
		start = after.GetRecorded().AsTime()
	}
	return many(ctx, c.pool, "ListUnansweredRunChatMessages", func() *v1.RunChatMessage { return &v1.RunChatMessage{} },
		unansweredQuery, from, to, start, after.GetRunId(), after.GetUserId(), int64(after.GetSeq()), limit)
}

// unansweredQuery takes from, to, the cursor's recorded time (from without a
// cursor), its run, member and seq, and the limit. $3 bounds the index scan
// and the row comparison drops what the cursor has passed.
const unansweredQuery = `SELECT m.record FROM run_messages m
	 WHERE m.recorded >= $1 AND m.recorded <= $2 AND m.recorded >= $3 AND m.record->>'role' = 'Member'
	   AND (m.recorded, m.run_id, m.user_id, m.seq) > ($3, $4, $5, $6)
	   AND NOT EXISTS (
	       SELECT 1 FROM run_messages n
	       WHERE n.run_id = m.run_id AND n.user_id = m.user_id AND n.seq > m.seq
	         AND (n.record->>'role' = 'Member' OR (n.record->>'inReplyTo')::bigint = m.seq))
	 ORDER BY m.recorded, m.run_id, m.user_id, m.seq LIMIT $7`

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
	_, err = tx.Exec(ctx, `INSERT INTO run_messages (run_id, user_id, seq, recorded, record) VALUES ($1, $2, $3, $4, $5)`,
		record.GetRunId(), record.GetUserId(), record.GetSeq(), record.GetRecorded().AsTime(), doc)
	return err
}
