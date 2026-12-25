//go:build integration

package postgres_test

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

// A reply whose proposal is on base 0, queued behind a save of revision 1,
// is refused once that commits: the run's lock serializes them, and the check
// after it reads the committed revision.
func TestRunChats_ReplyQueuedBehindSaveIsStale(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	runs, chats := postgres.NewRuns(pool), postgres.NewRunChats(pool)
	runID, topicID, userID := store.NewID(store.RunID), store.NewID(store.TopicID), store.NewID(store.UserID)
	if err := runs.CreateRun(ctx, &v1.Run{Id: runID, TopicId: topicID}); err != nil {
		t.Fatal(err)
	}
	if err := chats.SendRunChatMessage(ctx, &v1.RunChatMessage{TopicId: topicID, RunId: runID, UserId: userID, Role: v1.AnalysisChatMessage_Member, Text: "why?"}); err != nil {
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
	done := make(chan error)
	go func() {
		done <- chats.ReplyRunChatMessage(ctx, &v1.RunChatMessage{TopicId: topicID, RunId: runID, UserId: userID, Role: v1.AnalysisChatMessage_Agent, InReplyTo: 1,
			Text: "because", Proposal: &v1.RunChatMessage_Proposal{BaseRevision: 0}})
	}()
	time.Sleep(300 * time.Millisecond) // let the reply queue on the run's lock
	if _, err := tx.Exec(ctx, `INSERT INTO approved_runs (run_id, revision, record) VALUES ($1, 1, '{}')`, runID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; store.KindOf(err) != store.StaleRevision {
		t.Errorf("ReplyRunChatMessage queued behind a save = %v, want StaleRevision", err)
	}
	got, err := chats.ListRunChatMessages(ctx, topicID, runID, userID, 0)
	if err != nil || len(got) != 1 {
		t.Errorf("conversation = %v, %v, want the member's message alone", got, err)
	}
}

func TestRunChats_OneReplyPerMemberMessage(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	runs, chats := postgres.NewRuns(pool), postgres.NewRunChats(pool)
	runID, topicID, userID := store.NewID(store.RunID), store.NewID(store.TopicID), store.NewID(store.UserID)
	if err := runs.CreateRun(ctx, &v1.Run{Id: runID, TopicId: topicID}); err != nil {
		t.Fatal(err)
	}
	if err := chats.SendRunChatMessage(ctx, &v1.RunChatMessage{TopicId: topicID, RunId: runID, UserId: userID, Role: v1.AnalysisChatMessage_Member, Text: "why?"}); err != nil {
		t.Fatal(err)
	}
	reply := func(to uint32) error {
		return chats.ReplyRunChatMessage(ctx, &v1.RunChatMessage{TopicId: topicID, RunId: runID, UserId: userID, Role: v1.AnalysisChatMessage_Agent, Text: "because", InReplyTo: to})
	}
	if err := reply(1); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		to   uint32
		want store.Kind
	}{
		{"a second reply to one member message", 1, store.AlreadyExists},
		{"a reply to the agent's message", 2, store.InvalidContent},
		{"a reply to no message", 9, store.InvalidContent},
		{"a reply to 0", 0, store.InvalidContent},
	}
	for _, tc := range cases {
		if err := reply(tc.to); store.KindOf(err) != tc.want {
			t.Errorf("%s: reply = %v, want %q", tc.name, err, tc.want)
		}
	}
	got, err := chats.ListRunChatMessages(ctx, topicID, runID, userID, 0)
	if err != nil || len(got) != 2 {
		t.Errorf("conversation = %v, %v, want the member message and its one reply: a refusal stores nothing", got, err)
	}
	// The unique index holds a second reply that slips past the check.
	_, err = pool.Exec(ctx, `INSERT INTO run_messages (run_id, user_id, seq, record) VALUES ($1, $2, 3, '{"inReplyTo": 1}')`, runID, userID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Errorf("a second reply inserted past the check = %v, want unique_violation 23505", err)
	}
}
