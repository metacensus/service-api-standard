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
