// Package analysis serves the two AnalysisRoutes go/service leaves to the
// service: SendAnalysisChatMessage, which wakes the spec's agent once the message
// is stored, and CreateAnalysis, which starts the Analysis's worker. Its
// Reaper posts Failed an Analysis whose worker ends, or never starts, without
// posting. go/service serves the rest of AnalysisRoutes; Mount puts the two
// together. The package goes once go/service serves both.
package analysis

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/metacensus/library-api/go/auth"
	"github.com/metacensus/library-api/go/kit"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Config is what Routes needs.
type Config struct {
	// Store holds topics and their members.
	Store store.Store
	// Analyses holds specs, their conversations and analyses.
	Analyses store.Analyses
	// Handlers serves the rest of AnalysisRoutes, SendAnalysisChatMessage's
	// store write among it.
	Handlers *service.Handlers
	// Now mints recorded; defaults to time.Now.
	Now func() time.Time
	// Agent is told of each member's message once it is stored; nil tells
	// none.
	Agent Agent
	// Logger records the failures the service does not answer; defaults to
	// kit.NewLogger on stderr.
	Logger *slog.Logger
	// Worker is the caller the service binds to every Analysis it starts, the
	// one UpdateAnalysis admits; empty binds none. One identity serves every
	// session and Analysis, as one stats agent deployment does.
	Worker string
	// Runner starts each Analysis's worker; nil, or no Worker, starts none,
	// and CreateAnalysis answers 503.
	Runner Runner
}

// Runner starts Analyses on the workers that run their sandbox.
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
	Wake(ctx context.Context, sandbox v1.AnalysisSandbox_Kind, record *v1.AnalysisChatMessage) error
}

// Routes serves SendAnalysisChatMessage and CreateAnalysis; Mount mounts only
// those.
type Routes struct {
	server.UnimplementedAnalysisRoutes
	cfg Config
}

func New(cfg Config) *Routes {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = kit.NewLogger(os.Stderr)
	}
	return &Routes{cfg: cfg}
}

// SendAnalysisChatMessage is go/service's, then tells the spec's agent of the
// stored message. A session's sandbox never changes once it opens, so the
// store's read after the write is the one the write opened or found.
func (r *Routes) SendAnalysisChatMessage(ctx context.Context, req *v1.AnalysisChatMessageSendRequest) (*v1.AnalysisChatMessage, error) {
	record, err := r.cfg.Handlers.SendAnalysisChatMessage(ctx, req)
	if err != nil {
		return nil, err
	}
	sandbox, err := r.cfg.Analyses.AnalysisSessionSandbox(ctx, req.GetTopicId(), req.GetAnalysisSpecId())
	if err != nil {
		r.cfg.Logger.WarnContext(ctx, "the spec's session was not read",
			slog.String("event", "analysis_session_unread"),
			slog.String("analysis_spec_id", record.GetAnalysisSpecId()),
			slog.String("error", err.Error()))
		return record, nil
	}
	r.wake(ctx, sandbox, record)
	return record, nil
}

// wake tells the spec's agent of the stored message. The message stands
// whether or not it hears: a failure is logged and recorded on the spec's
// session as Failed, and the send answers as stored.
func (r *Routes) wake(parent context.Context, sandbox v1.AnalysisSandbox_Kind, record *v1.AnalysisChatMessage) {
	if r.cfg.Agent == nil {
		return
	}
	wakeCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), wakeTimeout)
	defer cancel()
	if err := r.cfg.Agent.Wake(wakeCtx, sandbox, record); err != nil {
		r.cfg.Logger.WarnContext(parent, "the spec's agent was not woken",
			slog.String("event", "analysis_agent_unwoken"),
			slog.String("analysis_spec_id", record.GetAnalysisSpecId()),
			slog.Uint64("seq", uint64(record.GetSeq())),
			slog.String("error", err.Error()))
		// A wake that timed out leaves wakeCtx expired, so the failure is
		// recorded under a deadline of its own.
		failCtx, cancelFail := context.WithTimeout(context.WithoutCancel(parent), wakeTimeout)
		defer cancelFail()
		if ferr := r.cfg.Analyses.FailAnalysisSession(failCtx, record.GetTopicId(), record.GetAnalysisSpecId(), r.cfg.Now()); ferr != nil {
			r.cfg.Logger.WarnContext(parent, "the spec's session was not marked failed",
				slog.String("event", "analysis_session_unfailed"),
				slog.String("analysis_spec_id", record.GetAnalysisSpecId()),
				slog.String("error", ferr.Error()))
		}
	}
}

// wakeTimeout bounds how long a send waits on the agent's workflow.
var wakeTimeout = 5 * time.Second

// CreateAnalysis is go/service's, but a sandbox no worker runs answers 503
// before anything is stored, and a worker that does not start leaves the
// Analysis Failed behind a 503 that carries no id.
func (r *Routes) CreateAnalysis(ctx context.Context, req *v1.AnalysisCreateRequest) (*v1.Analysis, error) {
	caller, merr := r.member(ctx, req.GetTopicId())
	if merr != nil {
		return nil, merr
	}
	sandbox, err := service.CheckAnalysisCreate(ctx, r.cfg.Analyses, req)
	if err != nil {
		return nil, err
	}
	if r.cfg.Worker == "" || r.cfg.Runner == nil || !r.cfg.Runner.Runs(sandbox) {
		return nil, unavailable("no runner for analyses in this sandbox is configured")
	}
	now := r.cfg.Now()
	record := &v1.Analysis{
		Id:             store.NewID(store.AnalysisID),
		Recorded:       timestamppb.New(now),
		Started:        timestamppb.New(now),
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

func (r *Routes) start(ctx context.Context, record *v1.Analysis) error {
	ctx = context.WithoutCancel(ctx)
	startCtx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	err := r.cfg.Runner.Start(startCtx, record)
	if err == nil {
		return nil
	}
	failed := proto.Clone(record).(*v1.Analysis)
	failed.Recorded = timestamppb.New(r.cfg.Now())
	failed.Status = v1.Analysis_Failed
	failed.Error = unstarted
	attrs := []any{slog.String("event", "analysis_unstarted"), slog.String("analysis_id", record.GetId()), slog.String("error", err.Error())}
	if perr := r.cfg.Analyses.UpdateAnalysis(ctx, r.cfg.Worker, failed); perr != nil {
		attrs = append(attrs, slog.String("post_error", perr.Error()))
	}
	r.cfg.Logger.ErrorContext(ctx, "the analysis's worker was not started", attrs...)
	return err
}

const startTimeout = 5 * time.Second

// unstarted is why an Analysis whose worker did not start failed.
const unstarted = "the analysis could not be started. Try running it again"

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
		return "", &server.Error{Status: http.StatusForbidden, Code: routes.CodeNotMember, Message: "only a topic's member may use this route"}
	}
	if err != nil {
		return "", mapErr(err)
	}
	return caller, nil
}

func callerOf(ctx context.Context) (string, *server.Error) {
	id, ok := auth.CallerFrom(ctx)
	if !ok || id == "" {
		return "", &server.Error{Status: http.StatusUnauthorized, Code: routes.CodeUnauthenticated, Message: "authentication required"}
	}
	return id, nil
}

func unavailable(msg string) *server.Error {
	return &server.Error{Status: http.StatusServiceUnavailable, Code: routes.CodeUnavailable, Message: msg}
}

// mapErr turns a store error into the contract's response, as go/service's
// does.
func mapErr(err error) *server.Error {
	e := func(status int, code routes.Code, msg string) *server.Error {
		return &server.Error{Status: status, Code: code, Message: msg, Err: err}
	}
	switch store.KindOf(err) {
	case store.NotFound:
		return e(http.StatusNotFound, routes.CodeNotFound, "not found")
	case store.InvalidContent:
		return e(http.StatusUnprocessableEntity, routes.CodeInvalidContent, "the request cannot be satisfied against current state")
	case store.Unavailable:
		return e(http.StatusServiceUnavailable, routes.CodeUnavailable, "the backend is temporarily unavailable")
	case store.StaleRevision:
		return e(http.StatusConflict, routes.CodeStaleRevision, "the revision is not the record's latest")
	case store.Unconfirmed:
		return e(http.StatusConflict, routes.CodeUnconfirmed, "no member has confirmed the spec revision")
	default:
		return e(http.StatusInternalServerError, routes.CodeInternal, "internal error")
	}
}
