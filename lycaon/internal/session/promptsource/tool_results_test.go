package promptsource

import (
	"crypto/sha256"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestToolResultsRequireSuccessfulStructuredDispatchForEnqueueFeedback(t *testing.T) {
	results := &ToolResults{Batch: batchcontrol.New(nil, nil, nil, nil, nil)}
	session := &api.Session{ID: "session"}
	for _, tc := range []struct {
		name, tool string
		succeeded  bool
		dispatch   *api.WorkerDispatch
		wantQueued bool
	}{
		{"dispatch", "task", true, &api.WorkerDispatch{WorkerID: " worker-1 "}, true},
		{"failed dispatch", "task", false, &api.WorkerDispatch{WorkerID: "worker-1"}, false},
		{"prose without dispatch", "task", true, nil, false},
		{"blank worker", "task", true, &api.WorkerDispatch{WorkerID: "  "}, false},
		{"different operation", "read", true, &api.WorkerDispatch{WorkerID: "worker-1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &tools.ToolInvocationOut{Dispatch: tc.dispatch, Facts: guidance.ToolResultFacts{}.WithCode(policycode.ToolOutputTruncated)}
			output := "worker-1 was queued"
			got := results.AfterTool(t.Context(), session, tc.tool, map[string]any{"agent_type": "implementer"}, output, tc.succeeded, out)
			if got != output || !out.Facts.HasCode(policycode.ToolOutputTruncated) {
				t.Fatalf("producer result changed: %q %+v", got, out.Facts)
			}
			if !tc.wantQueued {
				if out.Completion != nil {
					t.Fatalf("unconfirmed enqueue published completion: %+v", out.Completion)
				}
				return
			}
			want := &api.ToolCompletion{Operation: "worker_dispatch", State: "enqueued", ResourceKind: "worker", ResourceID: "worker-1"}
			if !reflect.DeepEqual(out.Completion, want) {
				t.Fatalf("completion=%+v, want %+v", out.Completion, want)
			}
		})
	}
}

func TestToolResultsWithoutSessionOrRuntimePreserveProducerFacts(t *testing.T) {
	facts := guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeRejected}.WithCode(policycode.ToolArgsInvalid)
	for _, tc := range []struct {
		results *ToolResults
		session *api.Session
	}{
		{nil, &api.Session{ID: "session"}},
		{&ToolResults{}, nil},
	} {
		res := tc.results.EnrichTool(t.Context(), tc.session, "task", nil, "producer output", facts, nil, 0)
		output, got := res.Output, res.Facts
		if output != "producer output" || !reflect.DeepEqual(got, facts) {
			t.Fatalf("unavailable enrichment changed producer result: %q %+v", output, got)
		}
	}
}

func TestParkedToolResultKeepsPostPolicyFactsWithoutCompletionEnrichment(t *testing.T) {
	results := &ToolResults{Policy: &policyfacts.Service{}, Enricher: &guidance.ToolOutputEnricher{}}
	facts := guidance.ToolResultFacts{}.WithCode(policycode.ToolOutputTruncated)
	completion := &api.ToolCompletion{Operation: "command", State: "parked", ResourceKind: "wait", ResourceID: "lease-1"}
	res := results.EnrichTool(t.Context(), &api.Session{ID: "session"}, "command", nil, "waiting for program", facts, completion, 0)
	output, got := res.Output, res.Facts
	if output != "waiting for program" || !reflect.DeepEqual(got, facts) {
		t.Fatalf("parked result changed: %q %+v", output, got)
	}
}

func TestEnrichToolDoesNotDoubleCountPythonOutsidePathsOrRefusals(t *testing.T) {
	results := &ToolResults{
		Policy:   &policyfacts.Service{},
		Enricher: guidance.NewToolOutputEnricher(&guidance.HintConfig{}, nil, nil),
		Guards: &turnguards.Service{
			Feedback:   &policyfeedback.Service{},
			Profiles:   &profiles.Service{},
			ToolPolicy: &policyfacts.Service{},
			Workspace:  &sessionscope.Service{},
		},
		WorkerState: workeroutcomes.NewState(workeroutcomes.StatePorts{}),
	}
	outside := &guidance.PythonOutsidePaths{
		Summary: &pythonruntime.OutsidePathSummary{
			Attempts: 1,
			Samples: []pythonruntime.OutsidePathSample{
				{Path: "/etc/secret", PathID: sha256.Sum256([]byte("/etc/secret"))},
			},
		},
		FolderVars: []string{"workspace"},
	}
	raised := guidance.ToolResultFacts{
		Confine: confine.Observation{
			Applied: true,
			Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel,
				Refusals: []confine.SandboxRefusal{
					{Operation: "open", Target: "/etc/secret", Count: 1},
				},
			},
		},
	}.WithPythonOutsidePaths(outside)

	got := results.EnrichTool(t.Context(), &api.Session{ID: "session"}, "command", nil, "command output", raised, nil, 0).Facts
	if got.PythonOutsidePaths == nil || got.PythonOutsidePaths.Summary == nil {
		t.Fatalf("PythonOutsidePaths lost during EnrichTool: %+v", got)
	}
	if got.PythonOutsidePaths.Summary.Attempts != 1 {
		t.Fatalf("PythonOutsidePaths attempts = %d, want 1", got.PythonOutsidePaths.Summary.Attempts)
	}
	if len(got.Confine.Refusals.Refusals) != 1 || got.Confine.Refusals.Refusals[0].Count != 1 {
		t.Fatalf("Confine.Refusals = %+v, want single refusal with count 1", got.Confine.Refusals)
	}
}
