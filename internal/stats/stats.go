// Package stats starts the stats workers' workflows on Temporal: a spec's
// agent session, which each member's message signal-with-starts, one per
// spec, an Analysis's run, which CreateAnalysis starts, one per Analysis, and
// the list of the stats library's calls, which ListAnalysisCalls runs.
// The sandbox names a session's and an Analysis's workflow type.
package stats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/metacensus/library-api/go/kit/propagate"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
)

// MessageSignal tells a session of a new message: an
// AnalysisChatMessageListRequest whose after is the seq before it, so the
// session reads it and anything it missed.
const MessageSignal = "message"

// SessionWorkflows is each sandbox's session workflow type.
var SessionWorkflows = map[v1.AnalysisSandbox_Kind]string{
	v1.AnalysisSandbox_StatsPython: "ConverseSpecPython",
	v1.AnalysisSandbox_StatsR:      "ConverseSpecR",
}

// AnalysisWorkflows is each sandbox's analysis workflow type; a sandbox it
// lacks runs no Analysis.
var AnalysisWorkflows = map[v1.AnalysisSandbox_Kind]string{
	v1.AnalysisSandbox_StatsPython: "AnalyzeTopicPython",
	v1.AnalysisSandbox_StatsR:      "AnalyzeTopicR",
}

// SessionWorkflowID is a spec's session workflow's id.
func SessionWorkflowID(specID string) string { return "analysis-session/" + specID }

// AnalysisWorkflowID is an Analysis's workflow's id.
func AnalysisWorkflowID(analysisID string) string { return "analysis/" + analysisID }

// Client is the client calls Workers makes.
type Client interface {
	SignalWithStartWorkflow(ctx context.Context, workflowID, signalName string, signalArg any,
		options client.StartWorkflowOptions, workflow any, workflowArgs ...any) (client.WorkflowRun, error)
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error)
	DescribeWorkflowExecution(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error)
}

// Workers is analysis.Agent, analysis.Runner, analysis.Workflows and
// service.Calls over Temporal.
type Workers struct {
	Client    Client
	TaskQueue string
	// close releases the client Dial made.
	close func()
}

// Close releases the client Dial made; a no-op otherwise.
func (w *Workers) Close() {
	if w.close != nil {
		w.close()
	}
}

// Dial is Workers over a lazy client of the namespace at address, in
// plaintext: it connects on the first start, so Temporal being down never
// stops the service starting.
func Dial(address, namespace, taskQueue string, logger *slog.Logger) (*Workers, error) {
	c, err := client.NewLazyClient(client.Options{
		HostPort:  address,
		Namespace: namespace,
		Logger:    temporallog.NewStructuredLogger(logger),
		// A workflow started from a request carries its id to the workers.
		ContextPropagators: []workflow.ContextPropagator{propagate.RequestID()},
	})
	if err != nil {
		return nil, fmt.Errorf("stats: temporal client: %w", err)
	}
	return &Workers{Client: c, TaskQueue: taskQueue, close: c.Close}, nil
}

// Wake signal-with-starts the session of record's spec. The workflow's
// input is the spec's AnalysisChatMessageListRequest, with after 0.
func (w *Workers) Wake(ctx context.Context, sandbox v1.AnalysisSandbox_Kind, record *v1.AnalysisChatMessage) error {
	workflow, ok := SessionWorkflows[sandbox]
	if !ok {
		return fmt.Errorf("stats: no session workflow for sandbox %s", sandbox)
	}
	id := SessionWorkflowID(record.GetAnalysisSpecId())
	spec := &v1.AnalysisChatMessageListRequest{TopicId: record.GetTopicId(), AnalysisSpecId: record.GetAnalysisSpecId()}
	signal := &v1.AnalysisChatMessageListRequest{TopicId: record.GetTopicId(), AnalysisSpecId: record.GetAnalysisSpecId(), After: record.GetSeq() - 1}
	_, err := w.Client.SignalWithStartWorkflow(ctx, id, MessageSignal, signal,
		client.StartWorkflowOptions{ID: id, TaskQueue: w.TaskQueue}, workflow, spec)
	if err != nil {
		return fmt.Errorf("stats: signal-with-start %s: %w", id, err)
	}
	return nil
}

// Runs reports whether the workers have an analysis workflow for sandbox.
func (w *Workers) Runs(sandbox v1.AnalysisSandbox_Kind) bool {
	_, ok := AnalysisWorkflows[sandbox]
	return ok
}

// Start starts record's workflow. Its input is the Analysis's
// AnalysisGetRequest, which the worker reads it by.
func (w *Workers) Start(ctx context.Context, record *v1.Analysis) error {
	workflow, ok := AnalysisWorkflows[record.GetSandbox()]
	if !ok {
		return fmt.Errorf("stats: no analysis workflow for sandbox %s", record.GetSandbox())
	}
	id := AnalysisWorkflowID(record.GetId())
	_, err := w.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: w.TaskQueue}, workflow,
		&v1.AnalysisGetRequest{TopicId: record.GetTopicId(), AnalysisId: record.GetId()})
	if err != nil {
		return fmt.Errorf("stats: start %s: %w", id, err)
	}
	return nil
}

// Gone reports whether analysisID's workflow has ended, in any state, or
// Temporal holds none by its id.
func (w *Workers) Gone(ctx context.Context, analysisID string) (bool, error) {
	id := AnalysisWorkflowID(analysisID)
	resp, err := w.Client.DescribeWorkflowExecution(ctx, id, "")
	var notFound *serviceerror.NotFound
	switch {
	case errors.As(err, &notFound):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("stats: describe %s: %w", id, err)
	}
	return resp.GetWorkflowExecutionInfo().GetStatus() != enums.WORKFLOW_EXECUTION_STATUS_RUNNING, nil
}

// ListCallsWorkflow is the workflow that answers the stats library's calls:
// it takes no input, runs no activity, and returns an AnalysisCallList as
// JSON.
const ListCallsWorkflow = "stats.v1.ListCalls"

// listCallsTimeout bounds a ListCallsWorkflow run and the wait for it, so a
// request fails rather than hangs when no stats worker polls the queue.
const listCallsTimeout = 5 * time.Second

// ListAnalysisCalls is service.Calls: it runs ListCallsWorkflow and decodes
// its list. The service and the worker deploy independently, so the decoder
// reads what both versions of the contract share and drops any field only
// the worker's knows.
func (w *Workers) ListAnalysisCalls(ctx context.Context) ([]*v1.AnalysisCall, error) {
	ctx, cancel := context.WithTimeout(ctx, listCallsTimeout)
	defer cancel()
	run, err := w.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: w.TaskQueue, WorkflowExecutionTimeout: listCallsTimeout}, ListCallsWorkflow)
	if err != nil {
		return nil, fmt.Errorf("stats: start %s: %w", ListCallsWorkflow, err)
	}
	var raw []byte
	if err := run.Get(ctx, &raw); err != nil {
		return nil, fmt.Errorf("stats: %s: %w", ListCallsWorkflow, err)
	}
	var list v1.AnalysisCallList
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("stats: decode %s: %w", ListCallsWorkflow, err)
	}
	return list.GetItems(), nil
}

// RunChatWorkflow is the run chat agent's workflow type; it takes the same
// MessageSignal.
const RunChatWorkflow = "ConverseRun"

// RunChatWorkflowID is the workflow of one member's conversation on a run.
func RunChatWorkflowID(topicID, runID, userID string) string {
	return "run-chat/" + topicID + "/" + runID + "/" + userID
}

// RunChat is runchat.Agent over Temporal: it wakes the run chat agent on its
// own task queue, through the client of the Workers it came from.
type RunChat struct {
	Client    Client
	TaskQueue string
}

// RunChat is the run chat agent's client, sharing w's connection.
func (w *Workers) RunChat(taskQueue string) *RunChat {
	return &RunChat{Client: w.Client, TaskQueue: taskQueue}
}

// Wake signal-with-starts the conversation of record's member on its run. The
// workflow's input is the conversation's RunChatMessageListRequest, with after
// 0, and the signal's the same with after the seq before record's.
func (r *RunChat) Wake(ctx context.Context, record *v1.RunChatMessage) error {
	id := RunChatWorkflowID(record.GetTopicId(), record.GetRunId(), record.GetUserId())
	conversation := &v1.RunChatMessageListRequest{TopicId: record.GetTopicId(), RunId: record.GetRunId(), UserId: record.GetUserId()}
	signal := &v1.RunChatMessageListRequest{TopicId: record.GetTopicId(), RunId: record.GetRunId(), UserId: record.GetUserId(), After: record.GetSeq() - 1}
	_, err := r.Client.SignalWithStartWorkflow(ctx, id, MessageSignal, signal,
		client.StartWorkflowOptions{ID: id, TaskQueue: r.TaskQueue}, RunChatWorkflow, conversation)
	if err != nil {
		return fmt.Errorf("stats: signal-with-start %s: %w", id, err)
	}
	return nil
}
