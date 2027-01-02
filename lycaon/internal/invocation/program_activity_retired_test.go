package invocation

import (
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// A stored execution of a form nothing runs any more keeps its own row.
func TestStoredExecutionsOfRetiredFormsKeepTheirRow(t *testing.T) {
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "load operations", err)
	declared, err := loadActivityDeclarations()
	testutil.FailErr(t, "load activity declarations", err)
	retired := manifest.CommandActivity.Retired
	check := func(t *testing.T, input activityInput, want nativemanifest.ActivityEntry) {
		t.Helper()
		input.receipt.EffectClasses = []string{string(toolcontract.CommandMutation)}
		if got := activityPresentationWith(declared, input); got != ruleOf(want) {
			t.Errorf("%+v presents as %+v, want %+v", input.receipt, got, ruleOf(want))
		}
	}
	for operation, history := range retired.Operations {
		for _, owner := range []string{history.Owner, ""} {
			check(t, activityInput{operation: operation, receipt: api.CommandExecutionReceipt{NativeCommand: operation, Owner: owner}}, history.Entries[0])
		}
	}
	for command, entries := range retired.Commands {
		check(t, activityInput{operation: command, receipt: api.CommandExecutionReceipt{NativeCommand: command, Owner: "filesystem"}}, entries[0])
	}
}
