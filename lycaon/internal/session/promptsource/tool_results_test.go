package promptsource

import (
	"crypto/sha256"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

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
