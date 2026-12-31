package promptsource

import (
	"context"
	"crypto/sha256"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubBatchState struct{}

func (stubBatchState) ForSessionWithReading(context.Context, *api.Session) workeroutcomes.SessionReading {
	return workeroutcomes.SessionReading{Parent: workeroutcomes.ParentReading{Known: true}}
}

type recordingBatchWorkflow struct {
	events []batch.Event
}

func (w *recordingBatchWorkflow) ApplyCoordinatorBatchEvent(_ context.Context, _ string, ev batch.Event, _ int) error {
	w.events = append(w.events, ev)
	return nil
}

func TestToolResultsRequireSuccessfulStructuredDispatchForEnqueueFeedback(t *testing.T) {
	sessionStore := storetest.New(t, "project-1")
	session, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create session", err)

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
			wf := &recordingBatchWorkflow{}
			bc := batchcontrol.New(sessionStore.Sessions, sessionStore.Transcript, stubBatchState{}, nil, nil)
			bc.SetWorkflow(wf)
			results := &ToolResults{Batch: bc}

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
				if len(wf.events) != 0 {
					t.Fatalf("unconfirmed enqueue advanced batch: %+v", wf.events)
				}
				return
			}
			want := &api.ToolCompletion{Operation: "worker_dispatch", State: "enqueued", ResourceKind: "worker", ResourceID: "worker-1"}
			if !reflect.DeepEqual(out.Completion, want) {
				t.Fatalf("completion=%+v, want %+v", out.Completion, want)
			}
			if len(wf.events) != 1 || wf.events[0] != batch.EventWriterTaskEnqueued {
				t.Fatalf("confirmed dispatch batch events = %+v, want [%v]", wf.events, batch.EventWriterTaskEnqueued)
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
		output, got := tc.results.EnrichTool(t.Context(), tc.session, "task", nil, "producer output", facts, nil, 0)
		if output != "producer output" || !reflect.DeepEqual(got, facts) {
			t.Fatalf("unavailable enrichment changed producer result: %q %+v", output, got)
		}
	}
}

type noTurnSurface struct{}

func (noTurnSurface) PromptTurnSurfaceID(string) string { return "" }

// A parked call still crosses post-tool policy. A refusal replaces the result
// and with it the producer's facts; otherwise the result stays as produced.
func TestParkedToolResultKeepsPostPolicyFactsWithoutCompletionEnrichment(t *testing.T) {
	facts := guidance.ToolResultFacts{}.WithCode(policycode.ToolOutputTruncated)
	completion := &api.ToolCompletion{Operation: "command", State: "parked", ResourceKind: "wait", ResourceID: "lease-1"}
	enrich := func(refusedTool string) (string, guidance.ToolResultFacts) {
		pipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{{
			SpecVersion: "1.0",
			ID:          "TEST_PARKED_POST_POLICY",
			Kind:        oar.KindPolicy,
			Anchor:      oar.AnchorToolPost,
			When:        `tool == "` + refusedTool + `"`,
			Effect:      oarcore.EffectBlock,
			Code:        policycode.GrepStoppedFiles,
			Enforcement: "enforce",
			OnError:     "fail_closed",
		}}), nil, oar.NewCounterStore())
		pipeline.EnableAnchor(oar.AnchorToolPost)
		policy := policyfacts.New(nil)
		policy.SetSources(nil, nil, nil, policyfeedback.New(), nil)
		policy.SetSurface(noTurnSurface{})
		policy.SetPipeline(pipeline)
		results := &ToolResults{Policy: policy, Enricher: &guidance.ToolOutputEnricher{}}
		return results.EnrichTool(t.Context(), &api.Session{ID: "session"}, "command", nil, "waiting for program", facts, completion, 0)
	}

	output, got := enrich("read")
	if output != "waiting for program" || !reflect.DeepEqual(got, facts) {
		t.Fatalf("permitted parked result changed: %q %+v", output, got)
	}
	output, got = enrich("command")
	if output == "waiting for program" || !got.HasCode(policycode.GrepStoppedFiles) || !got.ContentReplaced || got.Outcome != api.ToolResultOutcomeRejected {
		t.Fatalf("parked result skipped post-tool policy: %q %+v", output, got)
	}
	if got.HasCode(policycode.ToolOutputTruncated) {
		t.Fatalf("refused result still states facts about the replaced output: %+v", got)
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

	_, got := results.EnrichTool(t.Context(), &api.Session{ID: "session"}, "command", nil, "command output", raised, nil, 0)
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
