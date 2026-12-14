// Package stats wakes a spec's agent session in the stats workers, on
// Temporal: each member's message signal-with-starts the session's workflow,
// one per spec, whose type the spec's sandbox names.
package stats

import (
	"context"
	"fmt"
	"log/slog"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"
)

// MessageSignal tells a session of a new message: an
// AnalysisMessageListRequest whose after is the seq before it, so the
// session reads it and anything it missed.
const MessageSignal = "message"

// Workflows is each sandbox's session workflow type.
var Workflows = map[v1.AnalysisSandbox_Kind]string{
	v1.AnalysisSandbox_StatsPython: "ConverseSpecPython",
	v1.AnalysisSandbox_StatsR:      "ConverseSpecR",
}

// WorkflowID is a spec's session workflow's id.
func WorkflowID(specID string) string { return "analysis-session/" + specID }

// Starter is the client call Sessions makes.
type Starter interface {
	SignalWithStartWorkflow(ctx context.Context, workflowID, signalName string, signalArg any,
		options client.StartWorkflowOptions, workflow any, workflowArgs ...any) (client.WorkflowRun, error)
}

// Sessions is analysis.Agent over Temporal.
type Sessions struct {
	Starter   Starter
	TaskQueue string
	// close releases the client Dial made.
	close func()
}

// Close releases the client Dial made; a no-op otherwise.
func (s *Sessions) Close() {
	if s.close != nil {
		s.close()
	}
}

// Dial is Sessions over a lazy client of the namespace at address, in
// plaintext: it connects on the first wake, so Temporal being down never
// stops the service starting.
func Dial(address, namespace, taskQueue string, logger *slog.Logger) (*Sessions, error) {
	c, err := client.NewLazyClient(client.Options{
		HostPort:  address,
		Namespace: namespace,
		Logger:    temporallog.NewStructuredLogger(logger),
	})
	if err != nil {
		return nil, fmt.Errorf("stats: temporal client: %w", err)
	}
	return &Sessions{Starter: c, TaskQueue: taskQueue, close: c.Close}, nil
}

// Wake signal-with-starts the session of record's spec. The workflow's
// input is the spec's AnalysisMessageListRequest, with after 0.
func (s *Sessions) Wake(ctx context.Context, sandbox v1.AnalysisSandbox_Kind, record *v1.AnalysisMessage) error {
	workflow, ok := Workflows[sandbox]
	if !ok {
		return fmt.Errorf("stats: no session workflow for sandbox %s", sandbox)
	}
	spec := &v1.AnalysisMessageListRequest{TopicId: record.GetTopicId(), AnalysisSpecId: record.GetAnalysisSpecId()}
	signal := &v1.AnalysisMessageListRequest{TopicId: record.GetTopicId(), AnalysisSpecId: record.GetAnalysisSpecId(), After: record.GetSeq() - 1}
	_, err := s.Starter.SignalWithStartWorkflow(ctx, WorkflowID(record.GetAnalysisSpecId()), MessageSignal, signal,
		client.StartWorkflowOptions{ID: WorkflowID(record.GetAnalysisSpecId()), TaskQueue: s.TaskQueue}, workflow, spec)
	if err != nil {
		return fmt.Errorf("stats: signal-with-start %s: %w", WorkflowID(record.GetAnalysisSpecId()), err)
	}
	return nil
}
