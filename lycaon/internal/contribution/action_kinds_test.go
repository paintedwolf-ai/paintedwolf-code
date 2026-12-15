package contribution

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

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
