package settings

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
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
	for _, tool := range append(cfg.PathMutatingTools(), cfg.FileChanges.LandsWorkerFiles...) {
		arg := cfg.FileChanges.WhenArg[tool]
		if got, want := matches(tool, nil), arg == ""; got != want {
			t.Errorf("%s without arguments matches = %t, want %t", tool, got, want)
		}
		if arg != "" && !matches(tool, map[string]any{arg: "saved"}) {
			t.Errorf("%s with %s is not a write", tool, arg)
		}
	}
	if matches("read", nil) {
		t.Error("a read is a write")
	}
}
