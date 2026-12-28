//go:build integration

package postgres_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/worker"
)

// chat is a spec held in a fresh store, at revision 1 in sandbox.
type chat struct {
	t        *testing.T
	pool     *pgxpool.Pool
	as       *postgres.Analyses
	topicID  string
	specID   string
	revision uint32
}

func newConversation(t *testing.T, sandbox v1.AnalysisSandbox_Kind) *chat {
	t.Helper()
	pool := pgtest.Shared(t)
	c := &chat{t: t, pool: pool, as: postgres.NewAnalyses(pool), topicID: store.NewID(store.TopicID), specID: store.NewID(store.AnalysisSpecID), revision: 1}
	if err := c.as.CreateAnalysisSpec(t.Context(), &v1.AnalysisSpec{Id: c.specID, TopicId: c.topicID, Revision: 1, Sandbox: sandbox}); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *chat) message(role v1.AnalysisChatMessage_Role, text string) *v1.AnalysisChatMessage {
	return &v1.AnalysisChatMessage{TopicId: c.topicID, AnalysisSpecId: c.specID, Role: role, Text: text}
}

// send returns the message stored and the sandbox of the spec's session.
func (c *chat) send(text string) (*v1.AnalysisChatMessage, v1.AnalysisSandbox_Kind, error) {
	m := c.message(v1.AnalysisChatMessage_Member, text)
	if err := c.as.SendAnalysisChatMessage(c.t.Context(), m); err != nil {
		return m, v1.AnalysisSandbox_Unspecified, err
	}
	sandbox, err := c.as.AnalysisSessionSandbox(c.t.Context(), c.topicID, c.specID)
	return m, sandbox, err
}

func (c *chat) revise(sandbox v1.AnalysisSandbox_Kind) error {
	err := c.as.UpdateAnalysisSpec(c.t.Context(), &v1.AnalysisSpec{Id: c.specID, TopicId: c.topicID, Revision: c.revision + 1, Sandbox: sandbox})
	if err == nil {
		c.revision++
	}
	return err
}

func (c *chat) list(after uint32) []*v1.AnalysisChatMessage {
	c.t.Helper()
	got, err := c.as.ListAnalysisChatMessages(c.t.Context(), c.topicID, c.specID, after)
	if err != nil {
		c.t.Fatalf("ListAnalysisChatMessages: %v", err)
	}
	return got
}

func TestAnalyses_Conversation(t *testing.T) {
	t.Run("success - each message takes the next seq and lists after the one asked", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		if got := c.list(0); len(got) != 0 {
			t.Fatalf("a spec with no session lists %v, want none", got)
		}
		first, sandbox, err := c.send("why two studies?")
		if err != nil || sandbox != v1.AnalysisSandbox_StatsPython {
			t.Fatalf("send = %s, %v, want the session opened in StatsPython", sandbox, err)
		}
		reply := c.message(v1.AnalysisChatMessage_Agent, "the third is a duplicate")
		reply.InReplyTo = first.GetSeq()
		if err := c.as.ReplyAnalysisChatMessage(t.Context(), reply); err != nil {
			t.Fatal(err)
		}
		if first.GetSeq() != 1 || reply.GetSeq() != 2 {
			t.Errorf("seqs = %d, %d, want 1, 2", first.GetSeq(), reply.GetSeq())
		}
		if got := c.list(0); len(got) != 2 || got[0].GetText() != first.GetText() || got[1].GetSeq() != 2 {
			t.Errorf("list(0) = %v, want both in seq order", got)
		}
		if got := c.list(1); len(got) != 1 || got[0].GetRole() != v1.AnalysisChatMessage_Agent {
			t.Errorf("list(1) = %v, want the reply alone", got)
		}
	})

	t.Run("error - the first message without a sandbox is refused and opens nothing", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_Unspecified)
		if _, _, err := c.send("hello"); store.KindOf(err) != store.SandboxRequired {
			t.Fatalf("send = %v, want SandboxRequired", err)
		}
		if err := c.revise(v1.AnalysisSandbox_StatsR); err != nil {
			t.Fatalf("a revision naming a sandbox, with no session open = %v, want accepted", err)
		}
		if m, sandbox, err := c.send("hello"); err != nil || m.GetSeq() != 1 || sandbox != v1.AnalysisSandbox_StatsR {
			t.Errorf("send after naming a sandbox = %v, %s, %v, want seq 1 in StatsR", m, sandbox, err)
		}
	})

	t.Run("error - an unknown spec", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		c.specID = store.NewID(store.AnalysisSpecID)
		if _, _, err := c.send("hello"); store.KindOf(err) != store.NotFound {
			t.Errorf("send = %v, want NotFound", err)
		}
		if _, err := c.as.ListAnalysisChatMessages(t.Context(), c.topicID, c.specID, 0); store.KindOf(err) != store.NotFound {
			t.Errorf("list = %v, want NotFound", err)
		}
	})

	t.Run("error - another topic's spec", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		c.topicID = store.NewID(store.TopicID)
		if _, _, err := c.send("hello"); store.KindOf(err) != store.NotFound {
			t.Errorf("send = %v, want NotFound", err)
		}
	})

	t.Run("error - a reply before the session opens has no bound worker", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		if err := c.as.ReplyAnalysisChatMessage(t.Context(), c.message(v1.AnalysisChatMessage_Agent, "hi")); store.KindOf(err) != store.NotRunner {
			t.Errorf("reply = %v, want NotRunner", err)
		}
	})

	t.Run("error - a member message holds one reply, and a reply names a member message", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		asked, _, err := c.send("hello")
		if err != nil {
			t.Fatal(err)
		}
		reply := func(to uint32) error {
			m := c.message(v1.AnalysisChatMessage_Agent, "answer")
			m.InReplyTo = to
			return c.as.ReplyAnalysisChatMessage(t.Context(), m)
		}
		if err := reply(asked.GetSeq()); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name string
			to   uint32
			want store.Kind
		}{
			{"a second reply to one member message", asked.GetSeq(), store.AlreadyExists},
			{"a reply to the agent's message", 2, store.InvalidContent},
			{"a reply to no message", 9, store.InvalidContent},
			{"a reply to 0", 0, store.InvalidContent},
		}
		for _, tc := range cases {
			if err := reply(tc.to); store.KindOf(err) != tc.want {
				t.Errorf("%s: reply = %v, want %q", tc.name, err, tc.want)
			}
		}
		if got := c.list(0); len(got) != 2 {
			t.Errorf("list = %v, want the member message and its one reply: a refusal stores nothing", got)
		}
		// The unique index holds a second reply that slips past the check.
		_, err = c.pool.Exec(t.Context(), `INSERT INTO analysis_messages (spec_id, seq, record) VALUES ($1, 3, '{"inReplyTo": 1}')`, c.specID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
			t.Errorf("a second reply inserted past the check = %v, want unique_violation 23505", err)
		}
	})

	t.Run("success - a proposal reads back with its reasons", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		if _, _, err := c.send("hello"); err != nil {
			t.Fatal(err)
		}
		m := c.message(v1.AnalysisChatMessage_Agent, "try this")
		m.InReplyTo = 1
		m.Proposal = &v1.AnalysisChatMessage_Proposal{BaseRevision: 1, Sandbox: v1.AnalysisSandbox_StatsPython, Reasons: []*v1.AnalysisChatMessage_Proposal_Reason{
			{Part: v1.AnalysisSpec_Measure, Key: "measure", Why: "The studies report arm counts."},
			{Part: v1.AnalysisSpec_Step, Key: "pool", Param: "method", Why: "The studies differ in setting."},
		}}
		if err := c.as.ReplyAnalysisChatMessage(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		got := c.list(1)
		if len(got) != 1 || !proto.Equal(got[0].GetProposal(), m.GetProposal()) {
			t.Errorf("list = %v, want the reply with proposal %v", got, m.GetProposal())
		}
	})

	t.Run("error - a proposal is held to the spec's latest revision and the session's sandbox", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		if _, _, err := c.send("hello"); err != nil {
			t.Fatal(err)
		}
		propose := func(base uint32, sandbox v1.AnalysisSandbox_Kind) error {
			m := c.message(v1.AnalysisChatMessage_Agent, "try this")
			m.InReplyTo = 1
			m.Proposal = &v1.AnalysisChatMessage_Proposal{BaseRevision: base, Sandbox: sandbox}
			return c.as.ReplyAnalysisChatMessage(t.Context(), m)
		}
		cases := []struct {
			name    string
			base    uint32
			sandbox v1.AnalysisSandbox_Kind
			want    store.Kind
		}{
			{"a base other than the latest", 2, v1.AnalysisSandbox_StatsPython, store.StaleRevision},
			{"another sandbox", 1, v1.AnalysisSandbox_StatsR, store.SandboxChanged},
			{"no sandbox", 1, v1.AnalysisSandbox_Unspecified, store.SandboxChanged},
			{"the latest, in the session's sandbox", 1, v1.AnalysisSandbox_StatsPython, ""},
		}
		for _, tc := range cases {
			if err := propose(tc.base, tc.sandbox); store.KindOf(err) != tc.want || (tc.want == "" && err != nil) {
				t.Errorf("%s: reply = %v, want %q", tc.name, err, tc.want)
			}
		}
		if got := c.list(0); len(got) != 2 {
			t.Errorf("list = %v, want the message and the one accepted proposal: a refusal stores nothing", got)
		}
	})

	t.Run("error - once a session opens, a revision keeps its sandbox", func(t *testing.T) {
		c := newConversation(t, v1.AnalysisSandbox_StatsPython)
		if _, _, err := c.send("hello"); err != nil {
			t.Fatal(err)
		}
		for _, sb := range []v1.AnalysisSandbox_Kind{v1.AnalysisSandbox_StatsR, v1.AnalysisSandbox_Unspecified} {
			if err := c.revise(sb); store.KindOf(err) != store.SandboxChanged {
				t.Errorf("revise to %s = %v, want SandboxChanged", sb, err)
			}
		}
		if err := c.revise(v1.AnalysisSandbox_StatsPython); err != nil {
			t.Errorf("revise in the session's sandbox = %v, want accepted", err)
		}
	})
}

func TestRuns_HoldsCell(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Shared(t)
	runs := postgres.NewRuns(pool)
	runID, topicID := store.NewID(store.RunID), store.NewID(store.TopicID)
	if err := runs.CreateRun(ctx, &v1.Run{Id: runID, TopicId: topicID}); err != nil {
		t.Fatal(err)
	}
	if err := runs.CreateResult(ctx, &v1.Result{Id: store.NewID(store.ResultID), TopicId: topicID, RunId: runID, PaperId: store.NewID(store.PaperID),
		Rows: []*v1.ResultRow{{Key: "r1", Cells: []*v1.ResultCell{{Field: "n_events"}}}}}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		topicID string
		runID   string
		cell    *v1.AnalysisCell
		want    bool
	}{
		{"a cell the run holds", topicID, runID, &v1.AnalysisCell{RowId: "r1", Field: "n_events"}, true},
		{"another field of its row", topicID, runID, &v1.AnalysisCell{RowId: "r1", Field: "n_total"}, false},
		{"another row", topicID, runID, &v1.AnalysisCell{RowId: "r2", Field: "n_events"}, false},
		{"another topic's run", store.NewID(store.TopicID), runID, &v1.AnalysisCell{RowId: "r1", Field: "n_events"}, false},
		{"no run", topicID, "", &v1.AnalysisCell{RowId: "r1", Field: "n_events"}, false},
	}
	for _, tc := range cases {
		got, err := runs.HoldsCell(ctx, tc.topicID, tc.runID, tc.cell)
		if err != nil || got != tc.want {
			t.Errorf("%s: HoldsCell = %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestAnalyses_Reaches(t *testing.T) {
	ctx := t.Context()
	as := postgres.NewAnalyses(pgtest.Shared(t))
	topicID, runID, boundRun, revisedRun, doneRun := store.NewID(store.TopicID), store.NewID(store.RunID), store.NewID(store.RunID), store.NewID(store.RunID), store.NewID(store.RunID)
	spec := func(open bool, run string) string {
		id := store.NewID(store.AnalysisSpecID)
		if err := as.CreateAnalysisSpec(ctx, &v1.AnalysisSpec{Id: id, TopicId: topicID, Revision: 1, Sandbox: v1.AnalysisSandbox_StatsPython,
			Selection: &v1.AnalysisSelection{RunId: run}}); err != nil {
			t.Fatal(err)
		}
		if open {
			if err := as.SendAnalysisChatMessage(ctx, &v1.AnalysisChatMessage{TopicId: topicID, AnalysisSpecId: id, Text: "hi"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := as.SetAnalysisConfirmation(ctx, &v1.AnalysisConfirmation{TopicId: topicID, AnalysisSpecId: id, Revision: 1}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	analysis := func(specID string) string {
		id := store.NewID(store.AnalysisID)
		if err := as.CreateAnalysis(ctx, &v1.Analysis{Id: id, TopicId: topicID, AnalysisSpecId: specID, SpecRevision: 1, Status: v1.Analysis_Running}, "runner"); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// closed has no session; its analyses bind runner alone. Its revision 2
	// reads revisedRun, which none of them runs.
	opened, closed := spec(true, runID), spec(false, boundRun)
	if err := as.UpdateAnalysisSpec(ctx, &v1.AnalysisSpec{Id: closed, TopicId: topicID, Revision: 2, Sandbox: v1.AnalysisSandbox_StatsPython,
		Selection: &v1.AnalysisSelection{RunId: revisedRun}}); err != nil {
		t.Fatal(err)
	}
	// done's only Analysis has finished.
	done := spec(false, doneRun)
	ofOpened, running, finished, doneOnly := analysis(opened), analysis(closed), analysis(closed), analysis(done)
	for _, a := range []struct{ id, spec string }{{finished, closed}, {doneOnly, done}} {
		if err := as.UpdateAnalysis(ctx, "runner", &v1.Analysis{Id: a.id, TopicId: topicID, AnalysisSpecId: a.spec, SpecRevision: 1, Status: v1.Analysis_Complete}); err != nil {
			t.Fatal(err)
		}
	}
	session := func(r worker.Reach) worker.Reach { r.TopicID = topicID; return r }
	runner := func(r worker.Reach) worker.Reach { r.TopicID, r.Identity = topicID, "runner"; return r }
	cases := []struct {
		name  string
		reach worker.Reach
		want  bool
	}{
		{"a spec whose session opened", session(worker.Reach{SpecID: opened}), true},
		{"a spec with no session", session(worker.Reach{SpecID: closed}), false},
		{"an opened spec, from another topic", worker.Reach{TopicID: store.NewID(store.TopicID), SpecID: opened}, false},
		{"an opened spec's analysis", session(worker.Reach{AnalysisID: ofOpened}), true},
		{"an unknown analysis", session(worker.Reach{AnalysisID: store.NewID(store.AnalysisID)}), false},
		{"the run an opened spec reads", session(worker.Reach{RunID: runID}), true},
		{"another run", session(worker.Reach{RunID: store.NewID(store.RunID)}), false},
		{"nothing named", session(worker.Reach{}), false},
		{"its running analysis", runner(worker.Reach{AnalysisID: running}), true},
		{"its running analysis, as another", session(worker.Reach{Identity: "other", AnalysisID: running}), false},
		{"its running analysis, from another topic", worker.Reach{TopicID: store.NewID(store.TopicID), Identity: "runner", AnalysisID: running}, false},
		{"its spec at its revision", runner(worker.Reach{SpecID: closed, Revision: 1}), true},
		{"its spec at its revision, as another", session(worker.Reach{Identity: "other", SpecID: closed, Revision: 1}), false},
		{"its spec at another revision", runner(worker.Reach{SpecID: closed, Revision: 2}), false},
		{"its spec at its latest", runner(worker.Reach{SpecID: closed}), false},
		{"its revision's run", runner(worker.Reach{RunID: boundRun}), true},
		{"another revision's run", runner(worker.Reach{RunID: revisedRun}), false},
		{"its finished analysis", runner(worker.Reach{AnalysisID: finished}), false},
		{"its finished analysis, to post", runner(worker.Reach{AnalysisID: finished, Finished: true}), true},
		{"the spec of a finished analysis alone", runner(worker.Reach{SpecID: done, Revision: 1}), false},
		{"the run of a finished analysis alone", runner(worker.Reach{RunID: doneRun}), false},
	}
	for _, tc := range cases {
		got, err := as.Reaches(ctx, tc.reach)
		if err != nil || got != tc.want {
			t.Errorf("%s: Reaches = %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
