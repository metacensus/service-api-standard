//go:build integration

package postgres_test

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	_, err = pool.Exec(ctx, `INSERT INTO run_messages (run_id, user_id, seq, recorded, record) VALUES ($1, $2, 3, now(), '{"inReplyTo": 1}')`, runID, userID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Errorf("a second reply inserted past the check = %v, want unique_violation 23505", err)
	}
}

// The sweep lists a conversation's newest member message when no agent reply
// answers it and it was recorded within the window, and pages through them.
func TestRunChats_ListUnansweredRunChatMessages(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	runs, chats := postgres.NewRuns(pool), postgres.NewRunChats(pool)
	now := time.Now()
	from, to := now.Add(-30*time.Minute), now.Add(-2*time.Minute)

	type step struct {
		reply bool // an agent reply to the conversation's latest member message
		age   time.Duration
	}
	conversations := []struct {
		name  string
		steps []step
		// want is the seq listed, 0 for none.
		want uint32
	}{
		{"unanswered in the window", []step{{false, 10 * time.Minute}}, 1},
		{"answered", []step{{false, 10 * time.Minute}, {true, 9 * time.Minute}}, 0},
		{"too new", []step{{false, time.Minute}}, 0},
		{"too old", []step{{false, 40 * time.Minute}}, 0},
		{"a newer message supersedes an unanswered one", []step{{false, 20 * time.Minute}, {false, 10 * time.Minute}}, 2},
		{"a newer message after an answered one", []step{{false, 20 * time.Minute}, {true, 19 * time.Minute}, {false, 10 * time.Minute}}, 3},
		{"an unanswered message followed by one too new", []step{{false, 20 * time.Minute}, {false, time.Minute}}, 0},
	}
	want := map[string]uint32{}
	for _, c := range conversations {
		runID, topicID, userID := store.NewID(store.RunID), store.NewID(store.TopicID), store.NewID(store.UserID)
		if err := runs.CreateRun(ctx, &v1.Run{Id: runID, TopicId: topicID}); err != nil {
			t.Fatal(err)
		}
		var latest uint32
		for _, s := range c.steps {
			m := &v1.RunChatMessage{TopicId: topicID, RunId: runID, UserId: userID, Text: "x", Recorded: timestamppb.New(now.Add(-s.age))}
			if s.reply {
				m.Role, m.InReplyTo = v1.AnalysisChatMessage_Agent, latest
				if err := chats.ReplyRunChatMessage(ctx, m); err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				continue
			}
			m.Role = v1.AnalysisChatMessage_Member
			if err := chats.SendRunChatMessage(ctx, m); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			latest = m.Seq
		}
		if c.want != 0 {
			want[runID+"/"+userID] = c.want
		}
	}

	// One at a time, so each page's cursor is exercised.
	got := map[string]uint32{}
	var after *v1.RunChatMessage
	for {
		page, err := chats.ListUnansweredRunChatMessages(ctx, from, to, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		after = page[0]
		key := after.GetRunId() + "/" + after.GetUserId()
		if _, dup := got[key]; dup {
			t.Fatalf("%s listed twice", key)
		}
		got[key] = after.GetSeq()
	}
	if len(got) != len(want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
	for k, seq := range want {
		if got[k] != seq {
			t.Errorf("%s listed seq %d, want %d (all: %v)", k, got[k], seq, got)
		}
	}
}

var sortNode = regexp.MustCompile(`^\s*(->\s+)?Sort\s+\(`)

// A sweep page reads its window through run_messages_member_recorded in
// (recorded, run, member, seq) order, with no sort over the window: the plan
// holds no Sort node, only an Incremental Sort of the messages sharing a
// recorded time.
func TestRunChats_ListUnansweredRunChatMessagesPlan(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Fresh(t)
	now := time.Now()
	from, to := now.Add(-30*time.Minute), now.Add(-2*time.Minute)
	runs := postgres.NewRuns(pool)
	for r := 1; r <= 200; r++ {
		if err := runs.CreateRun(ctx, &v1.Run{Id: fmt.Sprintf("run-%d", r), TopicId: "topic"}); err != nil {
			t.Fatal(err)
		}
	}
	// 200 runs of 50 messages spread over a day, a minority in the window.
	if _, err := pool.Exec(ctx, `INSERT INTO run_messages (run_id, user_id, seq, recorded, record)
		SELECT 'run-' || r, 'user', s, $1::timestamptz - (r * 50 + s) * interval '10 seconds', '{"role":"Member"}'
		FROM generate_series(1, 200) r, generate_series(1, 50) s`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE run_messages`); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `EXPLAIN `+postgres.UnansweredQuery, from, to, from.Add(10*time.Minute), "run-1", "user", int64(1), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(plan, "\n")
	if !strings.Contains(text, "run_messages_member_recorded") {
		t.Errorf("the plan does not read run_messages_member_recorded:\n%s", text)
	}
	for _, line := range plan {
		if sortNode.MatchString(line) {
			t.Errorf("the plan sorts the window in one piece:\n%s", text)
			break
		}
	}
}
