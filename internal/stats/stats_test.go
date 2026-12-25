package stats

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/proto"
)

// fakeClient records the one call it takes, and answers a describe with
// status.
type fakeClient struct {
	id, signal, workflow string
	signalArg, input     any
	options              client.StartWorkflowOptions
	status               enums.WorkflowExecutionStatus
	err                  error
}

func (s *fakeClient) SignalWithStartWorkflow(_ context.Context, id, signal string, signalArg any, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error) {
	s.id, s.signal, s.signalArg, s.options, s.workflow = id, signal, signalArg, options, workflow.(string)
	if len(args) == 1 {
		s.input = args[0]
	}
	return nil, s.err
}

func (s *fakeClient) ExecuteWorkflow(_ context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error) {
	s.id, s.options, s.workflow = options.ID, options, workflow.(string)
	if len(args) == 1 {
		s.input = args[0]
	}
	return nil, s.err
}

func (s *fakeClient) DescribeWorkflowExecution(_ context.Context, id, _ string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	s.id = id
	if s.err != nil {
		return nil, s.err
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{Status: s.status}}, nil
}

func TestWorkers_Wake(t *testing.T) {
	record := &v1.AnalysisChatMessage{TopicId: "topc:1", AnalysisSpecId: "analysisspec:1", Seq: 3, Text: "why?"}
	spec := &v1.AnalysisChatMessageListRequest{TopicId: "topc:1", AnalysisSpecId: "analysisspec:1"}
	cases := []struct {
		name     string
		sandbox  v1.AnalysisSandbox_Kind
		err      error
		workflow string
		wantErr  bool
	}{
		{"success - a Python spec", v1.AnalysisSandbox_StatsPython, nil, "ConverseSpecPython", false},
		{"success - an R spec", v1.AnalysisSandbox_StatsR, nil, "ConverseSpecR", false},
		{"error - no sandbox", v1.AnalysisSandbox_Unspecified, nil, "", true},
		{"error - Temporal refuses", v1.AnalysisSandbox_StatsPython, errors.New("unavailable"), "ConverseSpecPython", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeClient{err: tc.err}
			err := (&Workers{Client: st, TaskQueue: "stats"}).Wake(t.Context(), tc.sandbox, record)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Wake = %v, want error %v", err, tc.wantErr)
			}
			if tc.workflow == "" {
				if st.id != "" {
					t.Errorf("signalled %s with no workflow to start", st.id)
				}
				return
			}
			if st.id != "analysis-session/analysisspec:1" || st.options.ID != st.id || st.options.TaskQueue != "stats" || st.workflow != tc.workflow || st.signal != "message" {
				t.Errorf("call = %s %+v %s %s, want the spec's session on stats", st.id, st.options, st.workflow, st.signal)
			}
			after := proto.Clone(spec).(*v1.AnalysisChatMessageListRequest)
			after.After = 2
			if !proto.Equal(st.signalArg.(proto.Message), after) || !proto.Equal(st.input.(proto.Message), spec) {
				t.Errorf("signal %v, input %v, want %v and %v", st.signalArg, st.input, after, spec)
			}
		})
	}
}

func TestWorkers_Start(t *testing.T) {
	charter := &v1.AnalysisGetRequest{TopicId: "topc:1", AnalysisId: "analysis:1"}
	cases := []struct {
		name     string
		sandbox  v1.AnalysisSandbox_Kind
		err      error
		workflow string
		wantErr  bool
	}{
		{"success - a Python analysis", v1.AnalysisSandbox_StatsPython, nil, "AnalyzeTopicPython", false},
		{"success - an R analysis", v1.AnalysisSandbox_StatsR, nil, "AnalyzeTopicR", false},
		{"error - no sandbox, which no workflow runs", v1.AnalysisSandbox_Unspecified, nil, "", true},
		{"error - Temporal refuses", v1.AnalysisSandbox_StatsPython, errors.New("unavailable"), "AnalyzeTopicPython", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeClient{err: tc.err}
			w := &Workers{Client: st, TaskQueue: "stats"}
			if runs := w.Runs(tc.sandbox); runs != (tc.workflow != "") {
				t.Errorf("Runs(%s) = %v, want %v", tc.sandbox, runs, tc.workflow != "")
			}
			err := w.Start(t.Context(), &v1.Analysis{Id: "analysis:1", TopicId: "topc:1", AnalysisSpecId: "analysisspec:1", Sandbox: tc.sandbox})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Start = %v, want error %v", err, tc.wantErr)
			}
			if tc.workflow == "" {
				if st.id != "" {
					t.Errorf("started %s with no workflow to start", st.id)
				}
				return
			}
			if st.id != "analysis/analysis:1" || st.options.TaskQueue != "stats" || st.workflow != tc.workflow || !proto.Equal(st.input.(proto.Message), charter) {
				t.Errorf("call = %+v %s %v, want analysis/analysis:1 on stats, %s, %v", st.options, st.workflow, st.input, tc.workflow, charter)
			}
		})
	}
}

func TestWorkers_Gone(t *testing.T) {
	cases := []struct {
		name    string
		status  enums.WorkflowExecutionStatus
		err     error
		want    bool
		wantErr bool
	}{
		{"success - running", enums.WORKFLOW_EXECUTION_STATUS_RUNNING, nil, false, false},
		{"success - completed, as one whose lease is denied ends", enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, nil, true, false},
		{"success - failed, as one that loses its lease ends", enums.WORKFLOW_EXECUTION_STATUS_FAILED, nil, true, false},
		{"success - terminated", enums.WORKFLOW_EXECUTION_STATUS_TERMINATED, nil, true, false},
		{"success - never started", 0, serviceerror.NewNotFound("workflow not found"), true, false},
		{"error - Temporal unreachable", 0, serviceerror.NewUnavailable("unavailable"), false, true},
		{"error - the namespace not found", 0, serviceerror.NewNamespaceNotFound("app-staging"), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeClient{status: tc.status, err: tc.err}
			gone, err := (&Workers{Client: c}).Gone(t.Context(), "analysis:1")
			if gone != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("Gone = %v, %v, want %v and error %v", gone, err, tc.want, tc.wantErr)
			}
			if c.id != "analysis/analysis:1" {
				t.Errorf("described %q, want analysis/analysis:1", c.id)
			}
		})
	}
}

// Dial connects on the first wake, so nothing listening is no error at start.
func TestDial_NeedsNoConnection(t *testing.T) {
	s, err := Dial("127.0.0.1:1", "app-staging", "stats", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("Dial with nothing listening = %v, want a client", err)
	}
	s.Close()
}

func TestRunChat_Wake(t *testing.T) {
	record := &v1.RunChatMessage{TopicId: "topc:1", RunId: "run:1", UserId: "user:1", Seq: 3, Text: "why?"}
	conversation := &v1.RunChatMessageListRequest{TopicId: "topc:1", RunId: "run:1", UserId: "user:1"}
	cases := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"success - the member's conversation", nil, false},
		{"error - Temporal refuses", errors.New("unavailable"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeClient{err: tc.err}
			err := (&Workers{Client: st, TaskQueue: "stats"}).RunChat("run-chat").Wake(t.Context(), record)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Wake = %v, want error %v", err, tc.wantErr)
			}
			if st.id != "run-chat/topc:1/run:1/user:1" || st.options.ID != st.id || st.options.TaskQueue != "run-chat" || st.workflow != "ConverseRun" || st.signal != "message" {
				t.Errorf("call = %s %+v %s %s, want the member's conversation on run-chat", st.id, st.options, st.workflow, st.signal)
			}
			after := proto.Clone(conversation).(*v1.RunChatMessageListRequest)
			after.After = 2
			if !proto.Equal(st.signalArg.(proto.Message), after) || !proto.Equal(st.input.(proto.Message), conversation) {
				t.Errorf("signal %v, input %v, want %v and %v", st.signalArg, st.input, after, conversation)
			}
		})
	}
}
