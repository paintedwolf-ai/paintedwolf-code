package workflowfixture

import (
	"strings"
	"testing"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestValidateSummaryRequiresEveryQuestionPhaseOnceInRightList(t *testing.T) {
	manifest := workflowdef.Manifest{
		ID:      "test-wf",
		Version: "1",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "clarify",
				OnEnter: workflowdef.PhaseOnEnter{
					RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
						Prompt:       "What should we build?",
						ResponseType: api.FeedbackResponseText,
					},
				},
			},
			{
				ID: "choose",
				OnEnter: workflowdef.PhaseOnEnter{
					RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
						Prompt:       "Pick a mode",
						ResponseType: api.FeedbackResponseSingleChoice,
						Options:      []string{"fast", "safe"},
					},
				},
			},
		},
	}

	// Missing feedback phase must fail.
	if err := validateFeedbackSummaryMatchesManifest(api.ComposeEffectiveSummary{}, manifest); err == nil || !strings.Contains(err.Error(), "clarify") {
		t.Fatalf("missing feedback phase err = %v, want error naming clarify", err)
	}
	// Missing decision phase must fail.
	if err := validateDecisionSummaryMatchesManifest(api.ComposeEffectiveSummary{}, manifest); err == nil || !strings.Contains(err.Error(), "choose") {
		t.Fatalf("missing decision phase err = %v, want error naming choose", err)
	}
	// Duplicate feedback phase must fail.
	dupFeedback := api.ComposeEffectiveSummary{
		Feedback: []api.ComposeFeedbackPhase{
			{ID: "clarify", Prompt: "What should we build?"},
			{ID: "clarify", Prompt: "What should we build?"},
		},
	}
	if err := validateFeedbackSummaryMatchesManifest(dupFeedback, manifest); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("duplicate feedback phase err = %v, want duplicate error", err)
	}
	// Choice phase placed in feedback list must fail.
	wrongList := api.ComposeEffectiveSummary{
		Feedback: []api.ComposeFeedbackPhase{
			{ID: "clarify", Prompt: "What should we build?"},
			{ID: "choose", Prompt: "Pick a mode"},
		},
	}
	if err := validateFeedbackSummaryMatchesManifest(wrongList, manifest); err == nil || !strings.Contains(err.Error(), "decision_phases") {
		t.Fatalf("choice phase in feedback list err = %v, want wrong-list error", err)
	}
	// Exact valid summary passes both checks.
	valid := api.ComposeEffectiveSummary{
		Feedback: []api.ComposeFeedbackPhase{
			{ID: "clarify", Prompt: "What should we build?"},
		},
		Decisions: []api.ComposeDecisionPhase{
			{ID: "choose", Prompt: "Pick a mode", Options: []string{"fast", "safe"}},
		},
	}
	if err := validateFeedbackSummaryMatchesManifest(valid, manifest); err != nil {
		t.Fatalf("valid feedback summary failed: %v", err)
	}
	if err := validateDecisionSummaryMatchesManifest(valid, manifest); err != nil {
		t.Fatalf("valid decision summary failed: %v", err)
	}
}
