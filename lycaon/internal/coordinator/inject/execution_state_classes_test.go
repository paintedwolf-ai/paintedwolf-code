package inject

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// A rejected call counts as a rejected change exactly when its tool's catalog
// row declares the file_change capability.
func TestRejectedChangeFollowsFileChangeCapability(t *testing.T) {
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load native tool manifest: %v", err)
	}
	for _, row := range cfg.ToolContractRows() {
		tool := row.Tool
		declared := false
		for _, capability := range cfg.ExecutionCapabilities[tool] {
			declared = declared || capability == "file_change"
		}
		result := executionReceipt(tool, tool, api.InvocationStatusRejected, "CODE_WITH_NO_PREREQUISITE").ToolResult
		if got := rejectedChange(result); got != declared {
			t.Errorf("%s: rejected change = %v, catalog file_change = %v", tool, got, declared)
		}
	}
}

// For every policy code, a rejected call that changes no files counts as a
// rejected change exactly when the code names a record as its prerequisite, and
// a later call that changed that record, or completed the declared tool, is noted
// on the row.
func TestPrerequisitesFollowPolicyDeclarations(t *testing.T) {
	entries, err := hintregistry.ListEffective()
	if err != nil {
		t.Fatalf("load policy properties: %v", err)
	}
	for _, entry := range entries {
		code, props := entry.Code, entry.Properties
		gated := executionReceipt("verify", "gated", api.InvocationStatusRejected, code)
		if got, want := rejectedChange(gated.ToolResult), props.PrerequisiteRecord != ""; got != want {
			t.Errorf("%s: rejected change = %v, names a record = %v", code, got, want)
		}
		for _, clears := range []struct{ tool, record string }{
			{toolcontract.ToolCommand, "plan"}, {toolcontract.ToolCommand, "result_acknowledgements"}, {toolcontract.ToolRequestTools, ""},
		} {
			rejected := executionReceipt(toolcontract.ToolWrite, "rejected", api.InvocationStatusRejected, code)
			later := executionReceipt(clears.tool, "later", api.InvocationStatusCompleted, "")
			want := props.PrerequisiteTool == clears.tool
			if clears.record != "" {
				later.ToolResult.RecordsChanged = []string{clears.record}
				want = props.PrerequisiteRecord == clears.record
			}
			ops := projectExecutionState(t.Context(), []api.Message{rejected, later}, ExecutionStateScope{}).Operations
			if noted := len(ops) > 0 && (ops[0].RecordAfter || ops[0].ToolRequestAfter); noted != want {
				t.Errorf("%s then %+v: prerequisite noted = %v, want %v", code, clears, noted, want)
			}
		}
	}
}
