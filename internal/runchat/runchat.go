// Package runchat serves SendRunChatMessage in place of go/service's: once a
// member's message is stored it wakes the run chat agent, and a Sweeper wakes
// the agent again for each message it has not answered. go/service serves the
// rest of RunChatRoutes; analysis.Mount puts them together. The package goes
// once go/service wakes the agent itself.
package runchat

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/metacensus/library-api/go/kit"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/service"
)

// Agent is the run chat agent, which a member's message wakes.
type Agent interface {
	// Wake starts the conversation of record's member on its run, if none
	// runs, and tells it of record. A wake is idempotent: the agent reads
	// each message once, by its seq.
	Wake(ctx context.Context, record *v1.RunChatMessage) error
}

// wakeTimeout bounds how long a send, or the sweep's one wake, waits on the
// agent's workflow.
var wakeTimeout = 5 * time.Second

// Config is what Routes needs.
type Config struct {
	// Handlers serves SendRunChatMessage's store write.
	Handlers *service.Handlers
	// Agent is told of each member's message once it is stored; nil tells
	// none.
	Agent Agent
	// Logger records the failures the service does not answer; defaults to
	// kit.NewLogger on stderr.
	Logger *slog.Logger
}

// Routes serves SendRunChatMessage.
type Routes struct {
	server.UnimplementedRunChatRoutes
	cfg Config
}

func New(cfg Config) *Routes {
	if cfg.Logger == nil {
		cfg.Logger = kit.NewLogger(os.Stderr)
	}
	return &Routes{cfg: cfg}
}

// SendRunChatMessage is go/service's, then tells the agent of the stored
// message. The message stands whether or not the agent hears: a failure is
// logged, and the sweep wakes it again.
func (r *Routes) SendRunChatMessage(ctx context.Context, req *v1.RunChatMessageSendRequest) (*v1.RunChatMessage, error) {
	record, err := r.cfg.Handlers.SendRunChatMessage(ctx, req)
	if err != nil {
		return nil, err
	}
	if r.cfg.Agent == nil {
		return record, nil
	}
	wakeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wakeTimeout)
	defer cancel()
	if err := r.cfg.Agent.Wake(wakeCtx, record); err != nil {
		logUnwoken(r.cfg.Logger, record, err)
	}
	return record, nil
}

func logUnwoken(logger *slog.Logger, record *v1.RunChatMessage, err error) {
	logger.Warn("the run chat agent was not woken",
		slog.String("event", "run_chat_agent_unwoken"),
		slog.String("topic_id", record.GetTopicId()),
		slog.String("run_id", record.GetRunId()),
		slog.String("user_id", record.GetUserId()),
		slog.Uint64("seq", uint64(record.GetSeq())),
		slog.String("error", err.Error()))
}
