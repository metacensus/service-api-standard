package analysis

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/analysis/conversation"
)

const (
	topicID = "topic-1"
	specID  = "spec-1"
	member  = "user-member"
	worker  = "system:serviceaccount:stats:agent"
)

// fakeStore holds one topic, whose one member is member.
type fakeStore struct{ store.Store }

func (fakeStore) GetTopic(_ context.Context, id string) (*v1.TopicSigned, error) {
	if id != topicID {
		return nil, store.NotFound
	}
	return &v1.TopicSigned{Id: id}, nil
}

func (fakeStore) GetMember(_ context.Context, _, userID string) (*v1.Member, error) {
	if userID != member {
		return nil, store.NotFound
	}
	return &v1.Member{Id: userID}, nil
}

// fakeAnalyses holds one spec, whose run holds one cell, and two analyses:
// "mine" of the spec, receipt holding "s1/estimate", and "theirs" of another.
type fakeAnalyses struct {
	conversation.Store
	sent []*v1.AnalysisMessage
	// session is the sandbox its spec's session opened in; StatsPython, the
	// spec's, by default.
	session v1.AnalysisSandbox_Kind
}

func (*fakeAnalyses) GetAnalysisSpec(_ context.Context, topic, spec string, _ uint32) (*v1.AnalysisSpec, error) {
	if topic != topicID || spec != specID {
		return nil, store.NotFound
	}
	return &v1.AnalysisSpec{Id: specID, Sandbox: v1.AnalysisSandbox_StatsPython, Selection: &v1.AnalysisSelection{RunId: "run-1"}}, nil
}

func (*fakeAnalyses) HoldsCell(_ context.Context, _, runID string, cell *v1.AnalysisCell) (bool, error) {
	return runID == "run-1" && cell.GetRowId() == "r1" && cell.GetField() == "n_events", nil
}

func (*fakeAnalyses) GetAnalysis(_ context.Context, _, id string) (*v1.Analysis, error) {
	switch id {
	case "mine":
		return &v1.Analysis{Id: id, AnalysisSpecId: specID, Receipt: &v1.AnalysisReceipt{Values: []*v1.AnalysisReceipt_Value{{Ref: "s1/estimate"}}}}, nil
	case "theirs":
		return &v1.Analysis{Id: id, AnalysisSpecId: "spec-2"}, nil
	}
	return nil, store.NotFound
}

func (f *fakeAnalyses) SendAnalysisMessage(_ context.Context, m *v1.AnalysisMessage) (v1.AnalysisSandbox_Kind, error) {
	f.sent = append(f.sent, m)
	m.Seq = uint32(len(f.sent))
	if f.session == v1.AnalysisSandbox_Unspecified {
		return v1.AnalysisSandbox_StatsPython, nil
	}
	return f.session, nil
}

func (f *fakeAnalyses) ReplyAnalysisMessage(ctx context.Context, m *v1.AnalysisMessage) error {
	_, err := f.SendAnalysisMessage(ctx, m)
	return err
}

// as is ctx carrying caller, as the session middleware leaves it.
func as(t *testing.T, caller string) context.Context {
	t.Helper()
	s := auth.NewMemorySessions()
	tok, err := s.Issue(t.Context(), caller)
	if err != nil {
		t.Fatal(err)
	}
	var ctx context.Context
	auth.Middleware(s)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
		ServeHTTP(nil, &http.Request{Header: http.Header{"Authorization": {"Bearer " + tok.Access}}})
	return ctx
}

func code(err error) string {
	var e *server.Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err != nil {
		return "untyped: " + err.Error()
	}
	return ""
}

func TestSendAnalysisMessage(t *testing.T) {
	send := func(about *v1.AnalysisMessage_About) *v1.AnalysisMessageSendRequest {
		return &v1.AnalysisMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID, Text: "why?", About: about}
	}
	cases := []struct {
		name   string
		caller string
		req    *v1.AnalysisMessageSendRequest
		want   string
	}{
		{"success - text alone", member, send(nil), ""},
		{"success - a cell the run holds", member, send(&v1.AnalysisMessage_About{Cell: &v1.AnalysisCell{RowId: "r1", Field: "n_events"}}), ""},
		{"success - a ref the spec's analysis holds", member, send(&v1.AnalysisMessage_About{AnalysisId: "mine", Step: "s1", Ref: "s1/estimate"}), ""},
		{"success - a quote alone", member, send(&v1.AnalysisMessage_About{Quote: "the x axis"}), ""},
		{"error - not a member", worker, send(nil), "not_member"},
		{"error - an unknown topic", member, &v1.AnalysisMessageSendRequest{TopicId: "topic-2", AnalysisSpecId: specID, Text: "why?"}, "not_found"},
		{"error - an unknown spec", member, &v1.AnalysisMessageSendRequest{TopicId: topicID, AnalysisSpecId: "spec-9", Text: "why?"}, "not_found"},
		{"error - empty text", member, &v1.AnalysisMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID, Text: " \n"}, "message_invalid"},
		{"error - an about naming nothing", member, send(&v1.AnalysisMessage_About{}), "message_invalid"},
		{"error - a step without its analysis", member, send(&v1.AnalysisMessage_About{Step: "s1", Quote: "x"}), "message_invalid"},
		{"error - a ref outside its step", member, send(&v1.AnalysisMessage_About{AnalysisId: "mine", Step: "s2", Ref: "s1/estimate"}), "message_invalid"},
		{"error - a cell the run does not hold", member, send(&v1.AnalysisMessage_About{Cell: &v1.AnalysisCell{RowId: "r2", Field: "n_events"}}), "invalid_content"},
		{"error - another spec's analysis", member, send(&v1.AnalysisMessage_About{AnalysisId: "theirs"}), "invalid_content"},
		{"error - a ref the receipt does not hold", member, send(&v1.AnalysisMessage_About{AnalysisId: "mine", Step: "s1", Ref: "s1/tau"}), "invalid_content"},
		{"error - an unknown analysis", member, send(&v1.AnalysisMessage_About{AnalysisId: "gone"}), "not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fa := &fakeAnalyses{}
			r := New(Config{Store: fakeStore{}, Analyses: fa, Worker: worker})
			got, err := r.SendAnalysisMessage(as(t, tc.caller), tc.req)
			if code(err) != tc.want {
				t.Fatalf("code = %q, want %q", code(err), tc.want)
			}
			if tc.want != "" {
				if len(fa.sent) != 0 {
					t.Errorf("stored %v on a refusal", fa.sent)
				}
				return
			}
			if got.GetSeq() != 1 || got.GetRole() != v1.AnalysisMessage_Member || got.GetUserId() != member || got.GetRecorded() == nil {
				t.Errorf("sent = %v, want seq 1 from %s, recorded", got, member)
			}
		})
	}
}

func TestReplyAnalysisMessage(t *testing.T) {
	in := func(field string) *v1.AnalysisFilter {
		return &v1.AnalysisFilter{Field: field, Operator: v1.AnalysisFilter_In, Values: []string{"yes"}}
	}
	reply := func(p *v1.AnalysisMessage_Proposal) *v1.AnalysisMessageReplyRequest {
		return &v1.AnalysisMessageReplyRequest{TopicId: topicID, AnalysisSpecId: specID, Text: "here", Proposal: p}
	}
	valid := &v1.AnalysisMessage_Proposal{BaseRevision: 1, Sandbox: v1.AnalysisSandbox_StatsPython, Selection: &v1.AnalysisSelection{
		Outcome: in("o"), Exposure: in("e"), Comparator: in("c"), Measure: v1.AnalysisMeasure_RiskRatio,
	}}
	cases := []struct {
		name   string
		worker string
		caller string
		req    *v1.AnalysisMessageReplyRequest
		want   string
	}{
		{"success - the bound worker", worker, worker, reply(nil), ""},
		{"success - a proposal the spec could hold", worker, worker, reply(valid), ""},
		{"error - a member", worker, member, reply(nil), "not_runner"},
		{"error - no worker bound", "", worker, reply(nil), "not_runner"},
		{"error - an unknown topic", worker, worker, &v1.AnalysisMessageReplyRequest{TopicId: "topic-2", AnalysisSpecId: specID, Text: "here"}, "not_found"},
		{"error - empty text", worker, worker, &v1.AnalysisMessageReplyRequest{TopicId: topicID, AnalysisSpecId: specID}, "message_invalid"},
		{"error - a proposal the spec could not hold", worker, worker, reply(&v1.AnalysisMessage_Proposal{BaseRevision: 1, Sandbox: v1.AnalysisSandbox_StatsPython}), "message_invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := New(Config{Store: fakeStore{}, Analyses: &fakeAnalyses{}, Worker: tc.worker})
			got, err := r.ReplyAnalysisMessage(as(t, tc.caller), tc.req)
			if code(err) != tc.want {
				t.Fatalf("code = %q, want %q", code(err), tc.want)
			}
			if tc.want == "" && (got.GetRole() != v1.AnalysisMessage_Agent || got.GetUserId() != "") {
				t.Errorf("reply = %v, want the agent's, naming no user", got)
			}
		})
	}
}

func TestMapErr(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{conversation.SandboxRequired, http.StatusConflict, "sandbox_required"},
		{conversation.SandboxChanged, http.StatusConflict, "sandbox_changed"},
		{store.StaleRevision, http.StatusConflict, "stale_revision"},
		{store.NotRunner, http.StatusForbidden, "not_runner"},
		{store.Unconfirmed, http.StatusConflict, "unconfirmed"},
		{store.NotFound, http.StatusNotFound, "not_found"},
		{errors.New("boom"), http.StatusInternalServerError, "internal"},
	}
	for _, tc := range cases {
		if got := mapErr(tc.err); got.Status != tc.status || got.Code != tc.code {
			t.Errorf("mapErr(%v) = %d %s, want %d %s", tc.err, got.Status, got.Code, tc.status, tc.code)
		}
	}
}

// agent records each wake and the sandbox it names, and fails with err.
type agent struct {
	woke    []*v1.AnalysisMessage
	sandbox v1.AnalysisSandbox_Kind
	err     error
}

func (a *agent) Wake(_ context.Context, sandbox v1.AnalysisSandbox_Kind, m *v1.AnalysisMessage) error {
	a.woke = append(a.woke, m)
	a.sandbox = sandbox
	return a.err
}

func TestSendAnalysisMessage_WakesTheAgent(t *testing.T) {
	send := &v1.AnalysisMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID, Text: "why?"}
	cases := []struct {
		name    string
		req     *v1.AnalysisMessageSendRequest
		session v1.AnalysisSandbox_Kind // the sandbox the store's write returns
		err     error
		woken   int
		wantLog bool
	}{
		{"success - the stored message, in the session's sandbox", send, v1.AnalysisSandbox_StatsPython, nil, 1, false},
		{"success - the session's sandbox, not the spec's as read before the write", send, v1.AnalysisSandbox_StatsR, nil, 1, false},
		{"success - an agent that fails leaves the send stored, and is logged", send, v1.AnalysisSandbox_StatsPython, errors.New("temporal down"), 1, true},
		{"error - a refused send wakes nothing", &v1.AnalysisMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID}, v1.AnalysisSandbox_StatsPython, nil, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			ag := &agent{err: tc.err}
			r := New(Config{Store: fakeStore{}, Analyses: &fakeAnalyses{session: tc.session}, Agent: ag, Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
			got, err := r.SendAnalysisMessage(as(t, member), tc.req)
			if len(ag.woke) != tc.woken {
				t.Fatalf("woke %d times, want %d", len(ag.woke), tc.woken)
			}
			if tc.woken == 1 && (err != nil || ag.woke[0] != got || got.GetSeq() != 1 || ag.sandbox != tc.session) {
				t.Errorf("send = %v, %v; woke with %v in %s, want the stored message in %s", got, err, ag.woke[0], ag.sandbox, tc.session)
			}
			if logged := strings.Contains(logs.String(), "analysis_agent_unwoken"); logged != tc.wantLog {
				t.Errorf("logged = %v, want %v: %s", logged, tc.wantLog, logs.String())
			}
		})
	}
}

// analyses holds specID at revision 1, confirmed, in StatsPython; 2,
// confirmed, naming no sandbox; 3, unconfirmed; and 4, confirmed, in StatsR.
// It records each Analysis created and each update, with its caller, and
// fails each update with postErr.
type analyses struct {
	conversation.Store
	created, updated []*v1.Analysis
	runner, updater  string
	postErr          error
}

func (*analyses) GetAnalysisSpec(_ context.Context, topic, spec string, revision uint32) (*v1.AnalysisSpec, error) {
	confirmed := &v1.AnalysisConfirmation{Revision: revision}
	specs := map[uint32]*v1.AnalysisSpec{
		1: {Sandbox: v1.AnalysisSandbox_StatsPython, Confirmation: confirmed},
		2: {Confirmation: confirmed},
		3: {Sandbox: v1.AnalysisSandbox_StatsPython},
		4: {Sandbox: v1.AnalysisSandbox_StatsR, Confirmation: confirmed},
	}
	held, ok := specs[revision]
	if topic != topicID || spec != specID || !ok {
		return nil, store.NotFound
	}
	return held, nil
}

func (a *analyses) CreateAnalysis(_ context.Context, record *v1.Analysis, runner string) error {
	a.created, a.runner = append(a.created, record), runner
	return nil
}

func (a *analyses) UpdateAnalysis(_ context.Context, caller string, record *v1.Analysis) error {
	a.updated, a.updater = append(a.updated, record), caller
	return a.postErr
}

// runner runs StatsPython alone, records each start, and fails with err.
type runner struct {
	started []*v1.Analysis
	err     error
}

func (*runner) Runs(sandbox v1.AnalysisSandbox_Kind) bool {
	return sandbox == v1.AnalysisSandbox_StatsPython
}

func (r *runner) Start(_ context.Context, record *v1.Analysis) error {
	r.started = append(r.started, record)
	return r.err
}

func TestCreateAnalysis(t *testing.T) {
	create := func(revision uint32, sandbox v1.AnalysisSandbox_Kind) *v1.AnalysisCreateRequest {
		return &v1.AnalysisCreateRequest{TopicId: topicID, AnalysisSpecId: specID, SpecRevision: revision, Sandbox: sandbox}
	}
	py := v1.AnalysisSandbox_StatsPython
	cases := []struct {
		name     string
		caller   string
		worker   string
		noRunner bool
		startErr error
		postErr  error
		req      *v1.AnalysisCreateRequest
		want     string
		stored   bool
	}{
		{"success - the revision's sandbox", member, worker, false, nil, nil, create(1, v1.AnalysisSandbox_Unspecified), "", true},
		{"success - the request's sandbox, the revision naming none", member, worker, false, nil, nil, create(2, py), "", true},
		{"success - the request naming the revision's sandbox", member, worker, false, nil, nil, create(1, py), "", true},
		{"error - not a member", worker, worker, false, nil, nil, create(1, py), "not_member", false},
		{"error - an unknown topic", member, worker, false, nil, nil, &v1.AnalysisCreateRequest{TopicId: "topic-2", AnalysisSpecId: specID, SpecRevision: 1}, "not_found", false},
		{"error - revision 0", member, worker, false, nil, nil, create(0, py), "analysis_invalid", false},
		{"error - a sandbox the contract does not name", member, worker, false, nil, nil, create(1, 9), "analysis_invalid", false},
		{"error - an unknown revision", member, worker, false, nil, nil, create(9, py), "not_found", false},
		{"error - an unconfirmed revision", member, worker, false, nil, nil, create(3, py), "unconfirmed", false},
		{"error - no sandbox named", member, worker, false, nil, nil, create(2, v1.AnalysisSandbox_Unspecified), "sandbox_required", false},
		{"error - a sandbox other than the revision's", member, worker, false, nil, nil, create(1, v1.AnalysisSandbox_StatsR), "invalid_content", false},
		{"error - a sandbox no worker runs", member, worker, false, nil, nil, create(4, v1.AnalysisSandbox_Unspecified), "unavailable", false},
		{"error - no runner configured", member, worker, true, nil, nil, create(1, py), "unavailable", false},
		{"error - no worker bound", member, "", false, nil, nil, create(1, py), "unavailable", false},
		{"error - a worker that does not start", member, worker, false, errors.New("temporal down"), nil, create(1, py), "unavailable", true},
		{"error - a worker that does not start, and a Failed post that fails", member, worker, false, errors.New("temporal down"), errors.New("db down"), create(1, py), "unavailable", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			fa, rn := &analyses{postErr: tc.postErr}, &runner{err: tc.startErr}
			cfg := Config{Store: fakeStore{}, Analyses: fa, Worker: tc.worker, Runner: rn, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			if tc.noRunner {
				cfg.Runner = nil
			}
			got, err := New(cfg).CreateAnalysis(as(t, tc.caller), tc.req)
			if code(err) != tc.want {
				t.Fatalf("code = %q, want %q", code(err), tc.want)
			}
			if stored := len(fa.created) == 1; stored != tc.stored {
				t.Fatalf("stored = %v, want %v", stored, tc.stored)
			}
			if !tc.stored {
				return
			}
			record := fa.created[0]
			if _, perr := store.ParseID(store.AnalysisID, record.GetId()); perr != nil || record.GetStatus() != v1.Analysis_Running || fa.runner != worker ||
				record.GetUserId() != member || record.GetSandbox() != py || record.GetSpecRevision() != tc.req.GetSpecRevision() || record.GetRecorded() == nil {
				t.Errorf("stored %v bound to %q, want a Running analysis in %s by %s, bound to %s", record, fa.runner, py, member, worker)
			}
			if len(rn.started) != 1 || rn.started[0] != record {
				t.Errorf("started %v, want the stored analysis", rn.started)
			}
			if tc.want == "" {
				if got != record || len(fa.updated) != 0 {
					t.Errorf("answered %v and updated %v, want the stored analysis, untouched", got, fa.updated)
				}
				return
			}
			if len(fa.updated) != 1 || fa.updater != worker || fa.updated[0].GetId() != record.GetId() ||
				fa.updated[0].GetStatus() != v1.Analysis_Failed || fa.updated[0].GetError() != "the stats worker could not be started" {
				t.Errorf("updated %v as %q, want the analysis Failed, by %s", fa.updated, fa.updater, worker)
			}
			if !strings.Contains(logs.String(), "analysis_unstarted") || strings.Contains(logs.String(), "post_error") != (tc.postErr != nil) {
				t.Errorf("logged %s, want analysis_unstarted, with a post_error only when the post failed", logs.String())
			}
		})
	}
}
