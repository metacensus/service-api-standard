package analysis

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"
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

// fakeAnalyses holds one spec in StatsPython, whose session, once a message
// is sent, opened in session.
type fakeAnalyses struct {
	store.Analyses
	sent []*v1.AnalysisChatMessage
	// session is the sandbox the spec's session opens in; StatsPython by
	// default.
	session v1.AnalysisSandbox_Kind
	// sessionErr fails AnalysisSessionSandbox.
	sessionErr error
	// sendErr fails SendAnalysisChatMessage, after the message is read.
	sendErr error
}

func (*fakeAnalyses) GetAnalysisSpec(_ context.Context, topic, spec string, _ uint32) (*v1.AnalysisSpec, error) {
	if topic != topicID || spec != specID {
		return nil, store.NotFound
	}
	return &v1.AnalysisSpec{Id: specID, Sandbox: v1.AnalysisSandbox_StatsPython}, nil
}

func (f *fakeAnalyses) SendAnalysisChatMessage(_ context.Context, m *v1.AnalysisChatMessage) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, m)
	m.Seq = uint32(len(f.sent))
	return nil
}

func (f *fakeAnalyses) AnalysisSessionSandbox(context.Context, string, string) (v1.AnalysisSandbox_Kind, error) {
	if f.sessionErr != nil {
		return v1.AnalysisSandbox_Unspecified, f.sessionErr
	}
	if f.session == v1.AnalysisSandbox_Unspecified {
		return v1.AnalysisSandbox_StatsPython, nil
	}
	return f.session, nil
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

func TestMapErr(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{store.StaleRevision, http.StatusConflict, "stale_revision"},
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
	woke    []*v1.AnalysisChatMessage
	sandbox v1.AnalysisSandbox_Kind
	err     error
}

func (a *agent) Wake(_ context.Context, sandbox v1.AnalysisSandbox_Kind, m *v1.AnalysisChatMessage) error {
	a.woke = append(a.woke, m)
	a.sandbox = sandbox
	return a.err
}

func TestSendAnalysisChatMessage_WakesTheAgent(t *testing.T) {
	send := &v1.AnalysisChatMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID, Text: "why?"}
	cases := []struct {
		name       string
		req        *v1.AnalysisChatMessageSendRequest
		caller     string
		session    v1.AnalysisSandbox_Kind // the sandbox the session opened in
		sessionErr error
		agentErr   error
		want       string
		woken      int
		logged     string
	}{
		{"success - the stored message, in the session's sandbox", send, member, v1.AnalysisSandbox_StatsPython, nil, nil, "", 1, ""},
		{"success - the session's sandbox, not the spec's", send, member, v1.AnalysisSandbox_StatsR, nil, nil, "", 1, ""},
		{"success - an agent that fails leaves the send stored, and is logged", send, member, v1.AnalysisSandbox_StatsPython, nil, errors.New("temporal down"), "", 1, "analysis_agent_unwoken"},
		{"success - a session that cannot be read leaves the send stored, and is logged", send, member, v1.AnalysisSandbox_StatsPython, errors.New("db down"), nil, "", 0, "analysis_session_unread"},
		{"error - a refused send wakes nothing", &v1.AnalysisChatMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID}, member, v1.AnalysisSandbox_StatsPython, nil, nil, "message_invalid", 0, ""},
		{"error - a non-member's send wakes nothing", send, worker, v1.AnalysisSandbox_StatsPython, nil, nil, "not_member", 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			ag, fa := &agent{err: tc.agentErr}, &fakeAnalyses{session: tc.session, sessionErr: tc.sessionErr}
			r := New(Config{
				Store:    fakeStore{},
				Analyses: fa,
				Handlers: service.New(service.Config{Store: fakeStore{}, Analyses: fa}),
				Agent:    ag,
				Logger:   slog.New(slog.NewJSONHandler(&logs, nil)),
			})
			got, err := r.SendAnalysisChatMessage(as(t, tc.caller), tc.req)
			if code(err) != tc.want {
				t.Fatalf("code = %q, want %q", code(err), tc.want)
			}
			if len(ag.woke) != tc.woken {
				t.Fatalf("woke %d times, want %d", len(ag.woke), tc.woken)
			}
			if tc.woken == 1 && (ag.woke[0] != got || got.GetSeq() != 1 || ag.sandbox != tc.session) {
				t.Errorf("woke with %v in %s, want the stored message %v in %s", ag.woke[0], ag.sandbox, got, tc.session)
			}
			for _, event := range []string{"analysis_agent_unwoken", "analysis_session_unread"} {
				if logged := strings.Contains(logs.String(), event); logged != (event == tc.logged) {
					t.Errorf("%s logged = %v, want %v: %s", event, logged, event == tc.logged, logs.String())
				}
			}
		})
	}
}

// analyses holds specID at revision 1, confirmed, in StatsPython; 2,
// confirmed, naming no sandbox; 3, unconfirmed; 4, confirmed, in StatsR; and 5,
// confirmed, in StatsPython, with no plan. Each but 5 has one step.
// It records each Analysis created and each update, with its caller, and
// fails each update with postErr.
type analyses struct {
	store.Analyses
	created, updated []*v1.Analysis
	runner, updater  string
	postErr          error
	// createErr fails CreateAnalysis, after the request is read and checked.
	createErr error
}

func (*analyses) GetAnalysisSpec(_ context.Context, topic, spec string, revision uint32) (*v1.AnalysisSpec, error) {
	confirmed := &v1.AnalysisConfirmation{Revision: revision}
	plan := []*v1.AnalysisStep{{Step: "s1", Call: "pool"}}
	specs := map[uint32]*v1.AnalysisSpec{
		1: {Sandbox: v1.AnalysisSandbox_StatsPython, Confirmation: confirmed, Plan: plan},
		2: {Confirmation: confirmed, Plan: plan},
		3: {Sandbox: v1.AnalysisSandbox_StatsPython, Plan: plan},
		4: {Sandbox: v1.AnalysisSandbox_StatsR, Confirmation: confirmed, Plan: plan},
		5: {Sandbox: v1.AnalysisSandbox_StatsPython, Confirmation: confirmed},
	}
	held, ok := specs[revision]
	if topic != topicID || spec != specID || !ok {
		return nil, store.NotFound
	}
	return held, nil
}

func (a *analyses) CreateAnalysis(_ context.Context, record *v1.Analysis, runner string) error {
	if a.createErr != nil {
		return a.createErr
	}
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
		{"error - a revision whose plan has no steps", member, worker, false, nil, nil, create(5, py), "analysis_invalid", false},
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
			// Each reading of the clock is a minute later than the last.
			clock := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
			cfg := Config{Store: fakeStore{}, Analyses: fa, Worker: tc.worker, Runner: rn, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
				Now: func() time.Time { clock = clock.Add(time.Minute); return clock }}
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
			if record.GetStarted() == nil || !record.GetStarted().AsTime().Equal(record.GetRecorded().AsTime()) {
				t.Errorf("started %v, want recorded %v", record.GetStarted(), record.GetRecorded())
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
				fa.updated[0].GetStatus() != v1.Analysis_Failed || fa.updated[0].GetError() != "the analysis could not be started. Try running it again" ||
				fa.updated[0].GetRecorded().AsTime().Equal(record.GetRecorded().AsTime()) {
				t.Errorf("updated %v as %q, want the analysis Failed, by %s", fa.updated, fa.updater, worker)
			}
			if got := fa.updated[0].GetStarted(); !got.AsTime().Equal(record.GetStarted().AsTime()) {
				t.Errorf("updated started %v, want %v kept", got, record.GetStarted())
			}
			if !strings.Contains(logs.String(), "analysis_unstarted") || strings.Contains(logs.String(), "post_error") != (tc.postErr != nil) {
				t.Errorf("logged %s, want analysis_unstarted, with a post_error only when the post failed", logs.String())
			}
		})
	}
}

// A 5xx's log line carries the error behind it and nothing of the request: the
// store fails after the request is read and checked, so what the request holds
// is in reach of the log.
func TestRoutes_LogTheErrorBehindA5xx(t *testing.T) {
	const marker = "request-marker-9f3a"
	fail := func(t *testing.T, rpc string, err error) (string, error) {
		t.Helper()
		var logs bytes.Buffer
		fa := &fakeAnalyses{sendErr: err}
		an := &analyses{createErr: err}
		r := New(Config{
			Store:    fakeStore{},
			Analyses: an,
			Handlers: service.New(service.Config{Store: fakeStore{}, Analyses: fa}),
			Worker:   worker,
			Runner:   &runner{},
			Logger:   slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		var got error
		switch rpc {
		case "SendAnalysisChatMessage":
			_, got = r.SendAnalysisChatMessage(as(t, member), &v1.AnalysisChatMessageSendRequest{TopicId: topicID, AnalysisSpecId: specID, Text: marker})
		case "CreateAnalysis":
			_, got = r.CreateAnalysis(as(t, member), &v1.AnalysisCreateRequest{TopicId: topicID, AnalysisSpecId: specID, SpecRevision: 1})
		}
		return logs.String(), got
	}
	cases := []struct {
		name    string
		rpc     string
		err     error
		status  int
		wantLog bool
	}{
		{"error - a send's store error is a 500, logged with its error", "SendAnalysisChatMessage", errors.New("connection refused"), http.StatusInternalServerError, true},
		{"error - a send's unavailable store is a 503, logged", "SendAnalysisChatMessage", store.Unavailable, http.StatusServiceUnavailable, true},
		{"error - a send's 4xx is not logged", "SendAnalysisChatMessage", store.NotFound, http.StatusNotFound, false},
		{"error - a create's store error is a 500, logged with its error", "CreateAnalysis", errors.New("connection refused"), http.StatusInternalServerError, true},
		{"error - a create's 4xx is not logged", "CreateAnalysis", store.NotFound, http.StatusNotFound, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := fail(t, tc.rpc, tc.err)

			var e *server.Error
			if !errors.As(err, &e) || e.Status != tc.status {
				t.Fatalf("err = %v, want a *server.Error with status %d", err, tc.status)
			}
			if logged := strings.Contains(out, `"event":"request_failed"`); logged != tc.wantLog {
				t.Fatalf("logged = %v, want %v: %s", logged, tc.wantLog, out)
			}
			if !tc.wantLog {
				return
			}
			for _, want := range []string{tc.err.Error(), `"rpc":"` + tc.rpc + `"`, `"status":` + strconv.Itoa(tc.status), `"level":"ERROR"`} {
				if !strings.Contains(out, want) {
					t.Errorf("log %s lacks %s", out, want)
				}
			}
			for _, leaked := range []string{marker, topicID, specID} {
				if strings.Contains(out, leaked) {
					t.Errorf("log carries the request's %q: %s", leaked, out)
				}
			}
		})
	}
}

func TestLogFault(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantLog string
	}{
		{"success - no error logs nothing", nil, ""},
		{"error - a plain error answers 500, logged", errors.New("plain failure"), `"status":500`},
		{"error - a typed 503, logged", unavailable("down"), `"status":503`},
		{"error - a 4xx logs nothing", &server.Error{Status: http.StatusConflict, Code: "stale_revision"}, ""},
		{"error - a status outside 100..599 answers 500, logged", &server.Error{Code: "zero"}, `"status":500`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			New(Config{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}).logFault("X", tc.err)

			if tc.wantLog == "" {
				if logs.Len() != 0 {
					t.Errorf("log = %s, want none", logs.String())
				}
				return
			}
			for _, want := range []string{tc.wantLog, tc.err.Error()} {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("log = %s, want it to contain %s", logs.String(), want)
				}
			}
		})
	}
}
