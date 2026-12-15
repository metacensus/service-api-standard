// Package analysis serves the AnalysisRoutes go/service leaves unimplemented:
// a spec's conversation with its agent, and CreateAnalysis, which starts the
// Analysis's worker. It holds UpdateAnalysisSpec to the spec's session.
// go/service serves the rest of AnalysisRoutes; Mount puts the two together.
// It goes once go/service serves the conversation itself
// (metacensus/library-api#325).
package analysis

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/metacensus/service-api-standard/internal/analysis/conversation"
)

// Config is what Routes needs.
type Config struct {
	// Store holds topics and their members.
	Store store.Store
	// Analyses holds specs and their conversations.
	Analyses conversation.Store
	// Handlers serves UpdateAnalysisSpec beneath the session's check.
	Handlers *service.Handlers
	// Now mints recorded; defaults to time.Now.
	Now func() time.Time
	// Agent is told of each member's message once it is stored; nil tells
	// none.
	Agent Agent
	// Logger records an agent that was not told; defaults to slog.Default.
	Logger *slog.Logger
	// Worker is the caller the service binds to every spec's session, the one
	// ReplyAnalysisMessage admits, and to every Analysis it starts, the one
	// UpdateAnalysis admits; empty binds none. One identity serves every
	// session and Analysis, as one stats agent deployment does.
	Worker string
	// Runner starts each Analysis's worker; nil, or no Worker, starts none,
	// and CreateAnalysis answers 503.
	Runner Runner
}

// Runner starts an Analysis's worker.
type Runner interface {
	// Runs reports whether an Analysis in sandbox has a worker to run it.
	Runs(sandbox v1.AnalysisSandbox_Kind) bool
	// Start starts the worker of record, stored Running and bound to
	// Config.Worker.
	Start(ctx context.Context, record *v1.Analysis) error
}

// Agent is the spec's agent session, which a member's message wakes.
type Agent interface {
	// Wake starts the session of record's spec in sandbox, if none runs, and
	// tells it of record.
	Wake(ctx context.Context, sandbox v1.AnalysisSandbox_Kind, record *v1.AnalysisMessage) error
}

// Routes serves the conversation's routes and UpdateAnalysisSpec; Mount
// mounts only those.
type Routes struct {
	server.UnimplementedAnalysisRoutes
	cfg Config
}

func New(cfg Config) *Routes {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Routes{cfg: cfg}
}

func (r *Routes) SendAnalysisMessage(ctx context.Context, req *v1.AnalysisMessageSendRequest) (*v1.AnalysisMessage, error) {
	caller, merr := r.member(ctx, req.GetTopicId())
	if merr != nil {
		return nil, merr
	}
	if err := checkMessage(req.GetText(), req.GetAbout()); err != nil {
		return nil, err
	}
	if _, aerr := r.heldAbout(ctx, req.GetTopicId(), req.GetAnalysisSpecId(), req.GetAbout()); aerr != nil {
		return nil, aerr
	}
	record := &v1.AnalysisMessage{
		Recorded:       timestamppb.New(r.cfg.Now()),
		TopicId:        req.GetTopicId(),
		AnalysisSpecId: req.GetAnalysisSpecId(),
		Role:           v1.AnalysisMessage_Member,
		UserId:         caller,
		Text:           req.GetText(),
		About:          req.GetAbout(),
	}
	// The session's sandbox, as the store's write read it: a revision landing
	// after heldAbout's read cannot wake the agent in another.
	sandbox, err := r.cfg.Analyses.SendAnalysisMessage(ctx, record)
	if err != nil {
		return nil, mapErr(err)
	}
	r.wake(ctx, sandbox, record)
	return record, nil
}

// wake tells the spec's agent of the stored message. The message stands
// whether or not it hears: a failure is logged, and the send answers as
// stored.
func (r *Routes) wake(ctx context.Context, sandbox v1.AnalysisSandbox_Kind, record *v1.AnalysisMessage) {
	if r.cfg.Agent == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wakeTimeout)
	defer cancel()
	if err := r.cfg.Agent.Wake(ctx, sandbox, record); err != nil {
		r.cfg.Logger.Warn("the spec's agent was not woken",
			slog.String("event", "analysis_agent_unwoken"),
			slog.String("analysis_spec_id", record.GetAnalysisSpecId()),
			slog.Uint64("seq", uint64(record.GetSeq())),
			slog.String("error", err.Error()))
	}
}

// wakeTimeout bounds how long a send waits on the agent's workflow.
const wakeTimeout = 5 * time.Second

func (r *Routes) ReplyAnalysisMessage(ctx context.Context, req *v1.AnalysisMessageReplyRequest) (*v1.AnalysisMessage, error) {
	caller, cerr := callerOf(ctx)
	if cerr != nil {
		return nil, cerr
	}
	if _, err := r.cfg.Store.GetTopic(ctx, req.GetTopicId()); err != nil {
		return nil, mapErr(err)
	}
	if r.cfg.Worker == "" || caller != r.cfg.Worker {
		return nil, mapErr(store.NotRunner)
	}
	if err := checkMessage(req.GetText(), req.GetAbout()); err != nil {
		return nil, err
	}
	if p := req.GetProposal(); p != nil {
		if err := checkSpec(&v1.AnalysisSpec{
			Question: p.GetQuestion(), Selection: p.GetSelection(), Comparability: p.GetComparability(),
			Plan: p.GetPlan(), Sandbox: p.GetSandbox(),
		}); err != nil {
			return nil, messageInvalid("the proposal: " + err.Error())
		}
	}
	if _, err := r.heldAbout(ctx, req.GetTopicId(), req.GetAnalysisSpecId(), req.GetAbout()); err != nil {
		return nil, err
	}
	record := &v1.AnalysisMessage{
		Recorded:       timestamppb.New(r.cfg.Now()),
		TopicId:        req.GetTopicId(),
		AnalysisSpecId: req.GetAnalysisSpecId(),
		Role:           v1.AnalysisMessage_Agent,
		Text:           req.GetText(),
		About:          req.GetAbout(),
		Proposal:       req.GetProposal(),
	}
	if err := r.cfg.Analyses.ReplyAnalysisMessage(ctx, record); err != nil {
		return nil, mapErr(err)
	}
	return record, nil
}

func (r *Routes) ListAnalysisMessages(ctx context.Context, req *v1.AnalysisMessageListRequest) (*v1.AnalysisMessageList, error) {
	if _, merr := r.member(ctx, req.GetTopicId()); merr != nil {
		return nil, merr
	}
	items, err := r.cfg.Analyses.ListAnalysisMessages(ctx, req.GetTopicId(), req.GetAnalysisSpecId(), req.GetAfter())
	if err != nil {
		return nil, mapErr(err)
	}
	return &v1.AnalysisMessageList{Items: items}, nil
}

// CreateAnalysis refuses what go/service's refuses, in its order, then
// stores the Analysis Running, bound to the worker, and starts it. A sandbox
// no worker runs is 503 before anything is stored; a worker that does not
// start leaves the Analysis Failed, and is 503 too.
func (r *Routes) CreateAnalysis(ctx context.Context, req *v1.AnalysisCreateRequest) (*v1.Analysis, error) {
	caller, merr := r.member(ctx, req.GetTopicId())
	if merr != nil {
		return nil, merr
	}
	if req.GetSpecRevision() == 0 {
		return nil, analysisInvalid("an analysis needs a spec revision")
	}
	if req.GetSandbox() != v1.AnalysisSandbox_Unspecified && !known(req.GetSandbox()) {
		return nil, analysisInvalid("the sandbox is not one the contract names")
	}
	spec, err := r.cfg.Analyses.GetAnalysisSpec(ctx, req.GetTopicId(), req.GetAnalysisSpecId(), req.GetSpecRevision())
	if err != nil {
		return nil, mapErr(err)
	}
	if spec.GetConfirmation() == nil {
		return nil, mapErr(store.Unconfirmed)
	}
	sandbox, want := spec.GetSandbox(), req.GetSandbox()
	switch {
	case want == v1.AnalysisSandbox_Unspecified && sandbox == v1.AnalysisSandbox_Unspecified:
		return nil, &server.Error{Status: http.StatusConflict, Code: "sandbox_required", Message: "neither the request nor the revision names a sandbox"}
	case want != v1.AnalysisSandbox_Unspecified && sandbox != v1.AnalysisSandbox_Unspecified && want != sandbox:
		return nil, invalidContent("the sandbox differs from the revision's")
	case sandbox == v1.AnalysisSandbox_Unspecified:
		sandbox = want
	}
	if r.cfg.Worker == "" || r.cfg.Runner == nil || !r.cfg.Runner.Runs(sandbox) {
		return nil, unavailable("no runner for analyses in this sandbox is configured")
	}
	record := &v1.Analysis{
		Id:             store.NewID(store.AnalysisID),
		Recorded:       timestamppb.New(r.cfg.Now()),
		TopicId:        req.GetTopicId(),
		AnalysisSpecId: req.GetAnalysisSpecId(),
		SpecRevision:   req.GetSpecRevision(),
		UserId:         caller,
		Sandbox:        sandbox,
		Status:         v1.Analysis_Running,
	}
	if err := r.cfg.Analyses.CreateAnalysis(ctx, record, r.cfg.Worker); err != nil {
		return nil, mapErr(err)
	}
	if err := r.start(ctx, record); err != nil {
		return nil, unavailable(unstarted)
	}
	return record, nil
}

// start starts record's worker, past the request's cancellation and within
// startTimeout. One that does not start is logged, and record is posted
// Failed for it.
func (r *Routes) start(ctx context.Context, record *v1.Analysis) error {
	ctx = context.WithoutCancel(ctx)
	startCtx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	err := r.cfg.Runner.Start(startCtx, record)
	if err == nil {
		return nil
	}
	r.cfg.Logger.Error("the analysis's worker was not started",
		slog.String("event", "analysis_unstarted"),
		slog.String("analysis_id", record.GetId()),
		slog.String("error", err.Error()))
	failed := proto.Clone(record).(*v1.Analysis)
	failed.Recorded = timestamppb.New(r.cfg.Now())
	failed.Status = v1.Analysis_Failed
	failed.Error = unstarted
	if ferr := r.cfg.Analyses.UpdateAnalysis(ctx, r.cfg.Worker, failed); ferr != nil {
		r.cfg.Logger.Error("the unstarted analysis was not posted Failed",
			slog.String("event", "analysis_unfailed"),
			slog.String("analysis_id", record.GetId()),
			slog.String("error", ferr.Error()))
	}
	return err
}

// startTimeout bounds how long a create waits on the analysis's workflow.
const startTimeout = 5 * time.Second

// unstarted is why an Analysis whose worker did not start failed, for a
// person.
const unstarted = "the stats worker could not be started"

// UpdateAnalysisSpec is go/service's, with the store's SandboxChanged
// answered as the contract's 409.
func (r *Routes) UpdateAnalysisSpec(ctx context.Context, req *v1.AnalysisSpecUpdateRequest) (*v1.AnalysisSpec, error) {
	spec, err := r.cfg.Handlers.UpdateAnalysisSpec(ctx, req)
	var e *server.Error
	if errors.As(err, &e) && store.KindOf(e.Err) == conversation.SandboxChanged {
		return nil, mapErr(e.Err)
	}
	return spec, err
}

// checkMessage refuses what the contract answers 400 message_invalid.
func checkMessage(text string, about *v1.AnalysisMessage_About) *server.Error {
	switch {
	case strings.TrimSpace(text) == "":
		return messageInvalid("a message needs text")
	case about == nil:
		return nil
	case about.GetCell() == nil && about.GetAnalysisId() == "" && about.GetQuote() == "":
		return messageInvalid("an about needs a cell, an analysis or a quote")
	case (about.GetStep() != "" || about.GetRef() != "") && about.GetAnalysisId() == "":
		return messageInvalid("an about with a step or a ref needs its analysis")
	case about.GetRef() != "" && !strings.HasPrefix(about.GetRef(), about.GetStep()+"/"):
		return messageInvalid("an about's ref does not start with its step")
	}
	return nil
}

// heldAbout refuses an about naming what the spec does not hold: 404 for an
// unknown spec or analysis, 422 for a cell its latest revision's run does not
// hold, another spec's analysis, or a ref that analysis's receipt does not
// hold. It reads before the store's write: a revision landing between the two
// leaves a cell checked against the run the message was written about.
func (r *Routes) heldAbout(ctx context.Context, topicID, specID string, about *v1.AnalysisMessage_About) (*v1.AnalysisSpec, *server.Error) {
	spec, err := r.cfg.Analyses.GetAnalysisSpec(ctx, topicID, specID, 0)
	if err != nil {
		return nil, mapErr(err)
	}
	if cell := about.GetCell(); cell != nil {
		held, err := r.cfg.Analyses.HoldsCell(ctx, topicID, spec.GetSelection().GetRunId(), cell)
		if err != nil {
			return nil, mapErr(err)
		}
		if !held {
			return nil, invalidContent("the latest revision's run holds no such cell")
		}
	}
	if id := about.GetAnalysisId(); id != "" {
		a, err := r.cfg.Analyses.GetAnalysis(ctx, topicID, id)
		if err != nil {
			return nil, mapErr(err)
		}
		if a.GetAnalysisSpecId() != specID {
			return nil, invalidContent("the analysis is another spec's")
		}
		if ref := about.GetRef(); ref != "" && !holdsRef(a.GetReceipt(), ref) {
			return nil, invalidContent("the analysis's receipt holds no such ref")
		}
	}
	return spec, nil
}

func holdsRef(receipt *v1.AnalysisReceipt, ref string) bool {
	for _, v := range receipt.GetValues() {
		if v.GetRef() == ref {
			return true
		}
	}
	return false
}

// member is the caller, once the caller is a member of the topic, as
// go/service checks it.
func (r *Routes) member(ctx context.Context, topicID string) (string, *server.Error) {
	caller, cerr := callerOf(ctx)
	if cerr != nil {
		return "", cerr
	}
	if _, err := r.cfg.Store.GetTopic(ctx, topicID); err != nil {
		return "", mapErr(err)
	}
	_, err := r.cfg.Store.GetMember(ctx, topicID, caller)
	if store.KindOf(err) == store.NotFound {
		return "", &server.Error{Status: http.StatusForbidden, Code: "not_member", Message: "only a topic's member may use this route"}
	}
	if err != nil {
		return "", mapErr(err)
	}
	return caller, nil
}

func callerOf(ctx context.Context) (string, *server.Error) {
	id, ok := auth.CallerFrom(ctx)
	if !ok || id == "" {
		return "", &server.Error{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "authentication required"}
	}
	return id, nil
}

func messageInvalid(msg string) *server.Error {
	return &server.Error{Status: http.StatusBadRequest, Code: "message_invalid", Message: msg}
}

func analysisInvalid(msg string) *server.Error {
	return &server.Error{Status: http.StatusBadRequest, Code: "analysis_invalid", Message: msg}
}

func unavailable(msg string) *server.Error {
	return &server.Error{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: msg}
}

func invalidContent(msg string) *server.Error {
	return &server.Error{Status: http.StatusUnprocessableEntity, Code: "invalid_content", Message: msg}
}

// mapErr turns a store error into the contract's response, as go/service's
// does, and the session's refusals besides.
func mapErr(err error) *server.Error {
	e := func(status int, code, msg string) *server.Error {
		return &server.Error{Status: status, Code: code, Message: msg, Err: err}
	}
	switch store.KindOf(err) {
	case store.NotFound:
		return e(http.StatusNotFound, "not_found", "not found")
	case store.InvalidContent:
		return e(http.StatusUnprocessableEntity, "invalid_content", "the request cannot be satisfied against current state")
	case store.Unavailable:
		return e(http.StatusServiceUnavailable, "unavailable", "the backend is temporarily unavailable")
	case store.StaleRevision:
		return e(http.StatusConflict, "stale_revision", "the revision is not the record's latest")
	case store.Unconfirmed:
		return e(http.StatusConflict, "unconfirmed", "no member has confirmed the spec revision")
	case store.NotRunner:
		return e(http.StatusForbidden, "not_runner", "the caller is not the worker bound to the write")
	case conversation.SandboxRequired:
		return e(http.StatusConflict, "sandbox_required", "the spec's latest revision names no sandbox")
	case conversation.SandboxChanged:
		return e(http.StatusConflict, "sandbox_changed", "the sandbox is not the one the spec's session opened in")
	default:
		return e(http.StatusInternalServerError, "internal", "internal error")
	}
}
