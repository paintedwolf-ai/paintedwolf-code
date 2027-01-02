package contribution

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Every rule that varies by action kind reads the kind's declared entry.
func TestEveryActionKindRuleReadsItsDeclaredEntry(t *testing.T) {
	treatments := []api.ContributionResultTreatment{"", "unknown"}
	for _, spec := range actionKindSpecs {
		treatments = append(treatments, spec.DefaultResult)
		treatments = append(treatments, spec.Results...)
	}
	if len(actionKindSpecs) != len(api.AllContributionActionKindValues()) {
		t.Fatalf("%d declared action kinds, %d entries", len(api.AllContributionActionKindValues()), len(actionKindSpecs))
	}
	for _, kind := range api.AllContributionActionKindValues() {
		if _, ok := actionKindSpecs[kind]; !ok {
			t.Fatalf("action kind %s has no entry", kind)
		}
	}
	for kind, spec := range actionKindSpecs {
		if !slices.Contains(api.AllContributionExecutorValues(), spec.Executor) ||
			!slices.Contains(api.AllContributionInvocationScopeValues(), spec.Invocation) ||
			!slices.Contains(api.AllContributionResultTreatmentValues(), spec.DefaultResult) {
			t.Fatalf("%s names an undeclared executor, invocation or result: %+v", kind, spec)
		}
		if spec.Policy == "" || spec.Executor == "" || spec.Invocation == "" || spec.DefaultResult == "" || spec.Icon == "" {
			t.Fatalf("%s declares an empty property: %+v", kind, spec)
		}
		if ProviderPolicyFor(kind) != spec.Policy || ExecutorFor(kind) != spec.Executor ||
			InvocationScopeFor(kind) != spec.Invocation || DefaultResultFor(kind) != spec.DefaultResult ||
			DefaultIconFor(kind) != spec.Icon {
			t.Errorf("%s: accessor disagrees with its entry", kind)
		}
		for _, result := range treatments {
			want := result == "" || slices.Contains(spec.Results, result)
			if got := validateResult(kind, result) == nil; got != want {
				t.Errorf("%s result %q admitted = %v, want %v", kind, result, got, want)
			}
		}
		action := validActionForKind(t, kind)
		if err := validateOperation(&Operation{Action: action}, true); err != nil {
			t.Errorf("%s valid base operation rejected: %v", kind, err)
		}
		err := validateAction(action, false)
		var authority authorityError
		if refused := errors.As(err, &authority); refused != (spec.Policy == PolicyStockOnly) {
			t.Errorf("%s non-stock authority refusal = %v (err %v)", kind, refused, err)
		}
		withInput := &Operation{Action: action, Input: []InputField{{ID: "instruction", Title: "Instruction", Type: PropertyString}}}
		if got := validateOperation(withInput, true) == nil; got != spec.ConsumesInput {
			t.Errorf("%s operation input admitted = %v, want %v", kind, got, spec.ConsumesInput)
		}
		withOutput := &Operation{Action: action, Output: []OutputField{{ID: "value", Type: PropertyString}}}
		if got := validateOperation(withOutput, true) == nil; got != spec.ProducesOutput {
			t.Errorf("%s operation output admitted = %v, want %v", kind, got, spec.ProducesOutput)
		}
	}
	if err := validateAction(Action{Kind: "unknown"}, true); err == nil {
		t.Error("unknown action kind admitted")
	}
	if err := validateResult("unknown", api.ContributionResultEffect); err == nil {
		t.Error("unknown action kind admitted a result")
	}
}

func validActionForKind(t *testing.T, kind api.ContributionActionKind) Action {
	t.Helper()
	switch kind {
	case api.ContributionActionEditorAction, api.ContributionActionOperation:
		return Action{Kind: kind, Ref: "acme/pack:target"}
	case api.ContributionActionWorkflowStart:
		return Action{Kind: kind, Workflow: "acme/pack:flow"}
	case api.ContributionActionMCPTool:
		return Action{Kind: kind, Requirement: "server", Tool: "run"}
	case api.ContributionActionComposerPrefill:
		return Action{Kind: kind, Text: "prefill"}
	case api.ContributionActionNavigate:
		return Action{Kind: kind, Destination: shellVocabulary.NavigateDestinations[0]}
	case api.ContributionActionExternalLink:
		return Action{Kind: kind, URL: "https://example.invalid/docs"}
	case api.ContributionActionNativeUI:
		return Action{Kind: kind, Handler: "native.open"}
	default:
		t.Fatalf("no valid fixture action for kind %q", kind)
		return Action{}
	}
}

func TestEditorTargetRequirementsFollowDeclaredShape(t *testing.T) {
	t.Parallel()
	type input = api.CommandInvokeContext
	contexts := []struct {
		in      input
		present []TargetKind
	}{
		{input{Instruction: " ", FindingID: " ", Symbol: " ", Path: " "}, nil},
		{input{Instruction: "review"}, []TargetKind{TargetInstruction}},
		{input{FindingID: "f"}, []TargetKind{TargetFinding}},
		{input{Symbol: "x"}, []TargetKind{TargetSymbol}},
		{input{Path: "src/a.go"}, []TargetKind{TargetFile}},
		{input{EndLine: 4}, nil},
		{input{StartLine: 3, EndLine: 2}, []TargetKind{TargetCaret}},
		{input{StartLine: 3, EndLine: 3}, []TargetKind{TargetCaret, TargetSelection}},
	}
	for kind := range targetKinds {
		witnessed := false
		for _, tc := range contexts {
			present := slices.Contains(tc.present, kind)
			witnessed = witnessed || present
			for _, required := range []bool{false, true} {
				target := EditorTarget{Kind: kind, Required: required}
				if target.SatisfiedBy(tc.in) != (!required || present) {
					t.Errorf("target %+v evaluated incorrectly with %+v", target, tc.in)
				}
			}
		}
		if !witnessed {
			t.Errorf("missing a positive context for %q", kind)
		}
	}
	for _, tc := range contexts {
		for _, kind := range tc.present {
			if targetKinds[kind] == nil {
				t.Errorf("missing declared shape for %q", kind)
			}
		}
		if (EditorTarget{Kind: "unrecognized"}).SatisfiedBy(tc.in) {
			t.Fatal("unrecognized target was accepted")
		}
	}
}

func TestMCPToolActionResultTreatmentValidation(t *testing.T) {
	t.Parallel()
	spec, ok := actionKindSpecs[api.ContributionActionMCPTool]
	if !ok {
		t.Fatal("missing actionKindSpecs entry for mcp_tool")
	}
	if spec.DefaultResult != api.ContributionResultOutput {
		t.Fatalf("mcp_tool DefaultResult = %q, want %q", spec.DefaultResult, api.ContributionResultOutput)
	}
	if got, want := spec.Results, api.ContributionResultTreatmentMcpToolValues(); !slices.Equal(got, want) {
		t.Fatalf("mcp_tool Results = %v, want generated mcp_tool group %v", got, want)
	}
	for _, allowed := range []api.ContributionResultTreatment{"", api.ContributionResultOutput, api.ContributionResultDiscard} {
		if err := validateResult(api.ContributionActionMCPTool, allowed); err != nil {
			t.Fatalf("validateResult(mcp_tool, %q) = %v, want nil", allowed, err)
		}
	}
	for _, rejected := range []api.ContributionResultTreatment{api.ContributionResultEffect, api.ContributionResultReceipt, "unknown_sink"} {
		if err := validateResult(api.ContributionActionMCPTool, rejected); err == nil {
			t.Fatalf("validateResult(mcp_tool, %q) = nil, want rejection", rejected)
		}
	}
}
