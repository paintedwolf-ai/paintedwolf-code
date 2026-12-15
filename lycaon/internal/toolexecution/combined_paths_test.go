package toolexecution

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestExportDoesNotGrantNativePathOwnership(t *testing.T) {
	args := map[string]any{"save_as": "notes.txt", "path": "ordinary", "path_targets": map[string]any{"read": []any{"forged"}, "write": []any{}}}
	var tc tools.ToolContext
	files := func(tool string) []string {
		targets := nativePathTargets(tool, args, tc)
		return filesForAction(tool, args, targets, tc.Invocation.NativeOperation, tc.Invocation.NativeStages)
	}
	want := []string{"ordinary", "@scratch/notes.txt"}
	if got := files("fetch_url"); !slices.Equal(got, want) {
		t.Fatalf("unbound declaration shadowed ordinary operands: %v", got)
	}
	if got := files("read"); !slices.Equal(got, []string{"ordinary"}) {
		t.Fatalf("ineligible export: %v", got)
	}
	tc.Invocation.NativeOperation = &toolcontract.BoundOperation{}
	if got := files("fetch_url"); !slices.Equal(got, want) {
		t.Fatalf("operation without stages: %v", got)
	}
	tc.Invocation.NativeStages = []toolcontract.ExecutionStage{{}}
	args["path_targets"] = map[string]any{"read": []any{}, "write": []any{}}
	args["stdout_to"] = "forged"
	if got := files("verify"); !slices.Equal(got, []string{"@scratch/notes.txt"}) {
		t.Fatalf("restored raw targets over native empty binding: %v", got)
	}
	args["save_as"] = "../../outside"
	if got := files("verify"); len(got) != 0 {
		t.Fatalf("invalid export became a path grant: %v", got)
	}
}
