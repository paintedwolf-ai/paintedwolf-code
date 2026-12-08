package inputs_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// shippedChoicePrompts returns every choice prompt a bundled workflow or
// workflow template declares.
func shippedChoicePrompts(t *testing.T) []workflowdef.UserFeedbackPrompt {
	t.Helper()
	var manifests []workflowdef.Manifest
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	manifests = append(manifests, registry.List()...)
	templates, err := workflowcomposition.LoadTemplatesFromDir(extpacks.Bundled(config.PlatformFlows.Join("_templates")))
	testutil.FailErr(t, "LoadTemplatesFromDir", err)
	for id, template := range templates {
		params := map[string]any{}
		for name := range template.Parameters {
			params[name] = "shipped"
		}
		raw, err := template.Expand(params)
		testutil.FailErr(t, "expand "+id, err)
		manifest, err := workflowdef.ParseManifestYAML(raw)
		testutil.FailErr(t, "parse "+id, err)
		manifests = append(manifests, manifest)
	}
	var out []workflowdef.UserFeedbackPrompt
	for _, manifest := range manifests {
		for _, phase := range manifest.PhaseDefs {
			if fb := phase.OnEnter.RequestUserFeedback; fb != nil && fb.ResolvedResponseType().IsChoice() {
				out = append(out, *fb)
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no shipped choice prompts")
	}
	return out
}

type decisionAnswer struct {
	choices []string
	// option is the declared option a one-choice answer names, else "".
	option string
}

func decisionAnswers(options []string, responseType workflowdef.FeedbackResponseType, allowOther bool) []decisionAnswer {
	var out []decisionAnswer
	for i, o := range options {
		out = append(out,
			decisionAnswer{choices: []string{o}, option: o},
			decisionAnswer{choices: []string{" " + strings.ToUpper(o) + " "}, option: o})
		if responseType == workflowdef.FeedbackResponseMultiChoice {
			out = append(out, decisionAnswer{choices: []string{o, options[(i+1)%len(options)]}})
		}
	}
	if allowOther {
		out = append(out, decisionAnswer{choices: []string{strings.Join(options, "+")}})
	}
	return out
}

// For every shipped choice prompt, a decision rejects exactly when the answer
// is one choice naming a declared reject option. Free text and several choices
// never reject.
func TestDecisionRejectsOnlyDeclaredRejectOptions(t *testing.T) {
	for promptIndex, shipped := range shippedChoicePrompts(t) {
		declarations := [][]string{shipped.RejectOptions, nil}
		for _, o := range shipped.Options {
			declarations = append(declarations, []string{o})
		}
		for _, rejects := range declarations {
			for _, responseType := range []workflowdef.FeedbackResponseType{workflowdef.FeedbackResponseSingleChoice, workflowdef.FeedbackResponseMultiChoice} {
				for _, allowOther := range []bool{false, true} {
					prompt := shipped
					prompt.ResponseType = responseType
					prompt.AllowOther = allowOther
					prompt.RejectOptions = rejects
					for _, answer := range decisionAnswers(prompt.Options, responseType, allowOther) {
						if responseType == workflowdef.FeedbackResponseSingleChoice && len(answer.choices) != 1 {
							continue
						}
						name := fmt.Sprintf("prompt%d/%v/%s/other=%v/%q", promptIndex, rejects, responseType, allowOther, answer.choices)
						t.Run(name, func(t *testing.T) {
							want := answer.option != "" && slices.Contains(rejects, answer.option)
							run := resolveDecision(t, prompt, answer.choices)
							if rejected := run.Status == api.WorkflowRunStatusPaused; rejected != want {
								t.Fatalf("rejected = %v want %v (status %q, phase %q)", rejected, want, run.Status, run.CurrentPhase)
							}
							if !want && run.CurrentPhase != "done" {
								t.Fatalf("phase = %q want done", run.CurrentPhase)
							}
						})
					}
				}
			}
		}
	}
}

func resolveDecision(t *testing.T, prompt workflowdef.UserFeedbackPrompt, choices []string) *api.WorkflowRun {
	t.Helper()
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "decision-flow",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{OnDecisionReject: &workflowdef.DecisionRejectControls{Pause: true}},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "pick",
				CompleteWhen:       "user_decision_received:pick",
				AdvanceWhenGateMet: workflowdef.AdvanceWhenGateMetAuto,
				OnEnter:            workflowdef.PhaseOnEnter{RequestUserFeedback: &prompt},
				Next:               "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"decision-flow@1.0.0": manifest})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "decision-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)
	run, err = mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "pick", choices, "")
	testutil.FailErr(t, "ResolveUserDecision", err)
	return run
}
