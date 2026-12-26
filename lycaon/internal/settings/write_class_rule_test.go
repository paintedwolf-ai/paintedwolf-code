package settings

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// An approval rule on writes holds for the calls that write, and leaves a call of
// the same tool that only reads alone.
func TestWriteClassRuleFollowsTheCall(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)
	rule := ApprovalRule{Category: ApprovalCategoryTool, Pattern: ToolClassWrite, Effect: ApprovalEffectAsk}
	matches := func(tool string, args map[string]any) bool {
		return ruleMatches(rule, hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: tool, Args: args}})
	}
	for tool, arg := range cfg.FileChanges.WhenArg {
		if matches(tool, nil) {
			t.Errorf("%s without %s matched write", tool, arg)
		}
		if !matches(tool, map[string]any{arg: "saved"}) {
			t.Errorf("%s with %s did not match write", tool, arg)
		}
	}
	for _, tool := range cfg.FileChanges.LandsWorkerFiles {
		if !matches(tool, nil) {
			t.Errorf("%s did not match write", tool)
		}
	}
	for _, tool := range cfg.MutatesContent {
		if !matches(tool, nil) {
			t.Errorf("%s did not match write", tool)
		}
	}
	for _, tool := range []string{"write", "edit", "delete", "move", "copy", "mkdir", "chmod", "chown"} {
		if !matches(tool, nil) {
			t.Errorf("%s did not match write", tool)
		}
	}
	for _, tool := range []string{"read", "git_commit", "http_request"} {
		if got, want := matches(tool, nil), toolcontract.WritesFiles(tool, nil); got != want {
			t.Errorf("%s matches = %t, want %t", tool, got, want)
		}
	}
}
