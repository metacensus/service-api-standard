package stats

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/proto"
)

// starter records the one call it takes.
type starter struct {
	id, signal, workflow string
	signalArg, input     any
	options              client.StartWorkflowOptions
	err                  error
}

func (s *starter) SignalWithStartWorkflow(_ context.Context, id, signal string, signalArg any, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error) {
	s.id, s.signal, s.signalArg, s.options, s.workflow = id, signal, signalArg, options, workflow.(string)
	if len(args) == 1 {
		s.input = args[0]
	}
	return nil, s.err
}

func (s *starter) ExecuteWorkflow(_ context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error) {
	s.id, s.options, s.workflow = options.ID, options, workflow.(string)
	if len(args) == 1 {
		s.input = args[0]
	}
	return nil, s.err
}

func TestWorkers_Wake(t *testing.T) {
	record := &v1.AnalysisMessage{TopicId: "topc:1", AnalysisSpecId: "analysisspec:1", Seq: 3, Text: "why?"}
	spec := &v1.AnalysisMessageListRequest{TopicId: "topc:1", AnalysisSpecId: "analysisspec:1"}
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
			st := &starter{err: tc.err}
			err := (&Workers{Starter: st, TaskQueue: "stats"}).Wake(t.Context(), tc.sandbox, record)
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
			after := proto.Clone(spec).(*v1.AnalysisMessageListRequest)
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
		{"error - an R analysis, which no workflow runs", v1.AnalysisSandbox_StatsR, nil, "", true},
		{"error - Temporal refuses", v1.AnalysisSandbox_StatsPython, errors.New("unavailable"), "AnalyzeTopicPython", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &starter{err: tc.err}
			w := &Workers{Starter: st, TaskQueue: "stats"}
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

// Dial connects on the first wake, so nothing listening is no error at start.
func TestDial_NeedsNoConnection(t *testing.T) {
	s, err := Dial("127.0.0.1:1", "app-staging", "stats", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("Dial with nothing listening = %v, want a client", err)
	}
	s.Close()
}
