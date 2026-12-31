package inputs_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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
	templates, err := workflowcomposition.LoadTemplatesEffective(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load stock workflow templates", err)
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

func decisionAnswers(options []string, responseType api.FeedbackResponseType, allowOther bool) []decisionAnswer {
	var out []decisionAnswer
	for i, o := range options {
		out = append(out,
			decisionAnswer{choices: []string{o}, option: o},
			decisionAnswer{choices: []string{" " + strings.ToUpper(o) + " "}, option: o})
		if responseType == api.FeedbackResponseMultiChoice {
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
			for _, responseType := range []api.FeedbackResponseType{api.FeedbackResponseSingleChoice, api.FeedbackResponseMultiChoice} {
				for _, allowOther := range []bool{false, true} {
					prompt := shipped
					prompt.ResponseType = responseType
					prompt.AllowOther = allowOther
					prompt.RejectOptions = rejects
					for _, answer := range decisionAnswers(prompt.Options, responseType, allowOther) {
						if responseType == api.FeedbackResponseSingleChoice && len(answer.choices) != 1 {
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
	ctx, mgr, run := awaitDecision(t, prompt, workflowdef.DecisionRejectControls{Pause: true})
	run, err := mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "pick", choices, "")
	testutil.FailErr(t, "ResolveUserDecision", err)
	return run
}

// A stored rejection takes effect also when a worker writes to the run at that moment.
func TestRejectionHoldsForARunWrittenMeanwhile(t *testing.T) {
	prompt := workflowdef.UserFeedbackPrompt{Prompt: "Go on?", ResponseType: api.FeedbackResponseSingleChoice, Options: []string{"yes", "no"}, RejectOptions: []string{"no"}}
	for name, tc := range map[string]struct {
		onReject workflowdef.DecisionRejectControls
		want     api.WorkflowRunStatus
	}{
		"cancel": {workflowdef.DecisionRejectControls{Cancel: true}, api.WorkflowRunStatusCanceled},
		"pause":  {workflowdef.DecisionRejectControls{Pause: true}, api.WorkflowRunStatusPaused},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, mgr, run := awaitDecision(t, prompt, tc.onReject)
			written := false
			mgr.Feedback.OnFeedbackResolved = func(ctx context.Context, _, runID, _, _ string) {
				written = true
				_, err := mgr.Vars.Stamp(ctx, runID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
					return runstate.SetHostVar(vars, "written_between", true), true, nil
				})
				testutil.FailErr(t, "write between", err)
			}
			_, err := mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "pick", []string{"no"}, "")
			testutil.FailErr(t, "reject", err)
			got, err := mgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "read the run", err)
			if !written || got.Status != tc.want {
				t.Fatalf("status = %q (written between: %v), want %q", got.Status, written, tc.want)
			}
		})
	}
}

// awaitDecision starts a run that waits for a choice.
func awaitDecision(t *testing.T, prompt workflowdef.UserFeedbackPrompt, onReject workflowdef.DecisionRejectControls) (context.Context, *workflow.RunManager, *api.WorkflowRun) {
	t.Helper()
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "decision-flow",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{OnDecisionReject: &onReject},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "pick",
				CompleteWhen:       "user_decision_received:pick",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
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
	return ctx, mgr, run
}
