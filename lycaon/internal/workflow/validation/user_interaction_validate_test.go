package validation

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestValidateUserInteractionGatesRejectsMismatchedFeedbackPhase(t *testing.T) {
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "bad-feedback",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:           "stub",
			CompleteWhen: "user_feedback_received:clarify",
			OnEnter: workflowdef.PhaseOnEnter{
				RequestUserFeedback: &workflowdef.UserFeedbackPrompt{Prompt: "Which API?"},
			},
		}},
	})
	errs := ValidateUserInteractionGates(m)
	if len(errs) == 0 {
		t.Fatal("expected validation errors")
	}
	found := false
	for _, e := range errs {
		if e.Code == "feedback_gate_phase_mismatch" || e.Code == "feedback_gate_phase_missing" {
			found = true
		}
	}
	if !found {
		t.Fatalf("errs = %+v", errs)
	}
}

func TestIntakeGateMissingAdviceIsAcceptedByValidator(t *testing.T) {
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "intake-missing-gate",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "intake",
				Intake:       []string{"security_scope"},
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Next:         "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	errs := ValidatePrimitiveManifest(m)
	var diag *api.ComposeValidationError
	for i := range errs {
		if errs[i].Code == "intake_gate_missing" {
			diag = &errs[i]
			break
		}
	}
	if diag == nil {
		t.Fatalf("expected intake_gate_missing diagnostic, got %+v", errs)
	}

	// Follow the diagnostic's Replacement advice: if it recommends hitl_consulted,
	// try that (which fails); if it names user_decision_received:<key>, apply that gate.
	var advisedGate string
	switch {
	case strings.Contains(diag.Replacement, "hitl_consulted"):
		advisedGate = "hitl_consulted:security_scope"
	case strings.Contains(diag.Replacement, "user_decision_received:security_scope"):
		advisedGate = "user_decision_received:security_scope"
	default:
		t.Fatalf("diagnostic replacement did not name a usable gate: %q", diag.Replacement)
	}

	m.PhaseDefs[0].Gates = []string{advisedGate}
	retryErrs := ValidatePrimitiveManifest(m)
	for _, e := range retryErrs {
		if e.Code == "intake_gate_missing" {
			t.Fatalf("applying advised gate %q still failed with intake_gate_missing (replacement was %q): %+v", advisedGate, diag.Replacement, retryErrs)
		}
	}
}

func TestValidateUserInteractionGatesAcceptsHitlConsultedWithoutOnEnter(t *testing.T) {
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "freeform-hitl",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "intake",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"hitl_consulted:intake"},
				Next:         "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	if errs := ValidateUserInteractionGates(m); len(errs) != 0 {
		t.Fatalf("hitl_consulted must not require on-enter feedback: %v", errs)
	}
}

func TestValidateUserInteractionGatesAcceptsAlignedFeedbackPhase(t *testing.T) {
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "good-feedback",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:           "clarify",
			CompleteWhen: "user_feedback_received:clarify",
			OnEnter: workflowdef.PhaseOnEnter{
				RequestUserFeedback: &workflowdef.UserFeedbackPrompt{Prompt: "Which API?"},
			},
		}},
	})
	if errs := ValidateUserInteractionGates(m); len(errs) != 0 {
		t.Fatalf("errs = %+v", errs)
	}
}

func TestValidateUserInteractionGatesRejectsDecisionMismatch(t *testing.T) {
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "bad-decision",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:           "confirm",
			CompleteWhen: "user_decision:other,yes",
			OnEnter: workflowdef.PhaseOnEnter{
				RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
					Prompt:       "Proceed?",
					ResponseType: api.FeedbackResponseSingleChoice,
					Options:      []string{"yes", "no"},
				},
			},
		}},
	})
	errs := ValidateUserInteractionGates(m)
	if len(errs) == 0 {
		t.Fatal("expected validation errors")
	}
	if !strings.Contains(errs[0].Code, "decision_gate") {
		t.Fatalf("errs = %+v", errs)
	}
}

func TestValidateUserInteractionGatesReportsActualPredicateField(t *testing.T) {
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "field-accuracy",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "review",
				EntryWhen:    "user_feedback_received:missing_entry",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"user_feedback_received:missing_gate"},
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "approve", To: "done", When: "user_decision:missing_choice,yes"},
				},
				Next: "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	errs := ValidateUserInteractionGates(m)
	gotFields := map[string]bool{}
	for _, e := range errs {
		gotFields[e.Field] = true
	}
	for _, want := range []string{
		"phases[review].entry_when",
		"phases[review].gates[0]",
		"phases[review].transitions[approve].when",
	} {
		if !gotFields[want] {
			t.Fatalf("expected diagnostic on field %q, got fields %+v (errs=%+v)", want, gotFields, errs)
		}
	}
	if gotFields["phases[review].complete_when"] {
		t.Fatalf("unexpected diagnostic attributed to phases[review].complete_when: %+v", errs)
	}
}
