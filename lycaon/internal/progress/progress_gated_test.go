package progress

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTurnHasProgressGatedTool(t *testing.T) {
	if !TurnHasProgressGatedTool([]string{"read", "workers.insert"}) {
		t.Fatal("workers.insert should be progress-gated")
	}
	if TurnHasProgressGatedTool([]string{"read", "web_search"}) {
		t.Fatal("web_search is not progress-gated")
	}
	if !TurnHasProgressGatedTool([]string{"read", "write"}) {
		t.Fatal("write should be progress-gated")
	}
	if !IsProgressGatedTool("restore_version") {
		t.Fatal("restore_version should be progress-gated")
	}
}

func TestFirstProgressGatedTool(t *testing.T) {
	if got := FirstProgressGatedTool([]string{"read", "write"}); got != "write" {
		t.Fatalf("got %q want write", got)
	}
	if got := FirstProgressGatedTool([]string{"read", "web_search"}); got != "workers.insert" {
		t.Fatalf("got %q want workers.insert default when no progress-gated tool", got)
	}
	if got := FirstProgressGatedTool([]string{"read"}); got != "workers.insert" {
		t.Fatalf("default = %q want workers.insert", got)
	}
}

func TestProgressGatedToolAttemptedSinceBoundary_countsRejectedCommand(t *testing.T) {
	rejected := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", Outcome: api.ToolResultOutcomeRejected, Codes: []string{policycode.ProgressMissing.String()}}}
	readMsg := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "read", Outcome: api.ToolResultOutcomeCompleted}}

	if !ProgressGatedToolAttemptedSinceBoundary([]api.Message{rejected}, 0) {
		t.Fatal("rejected progress-gated tool at boundary 0 must count as attempted")
	}
	if ProgressGatedToolAttemptedSinceBoundary([]api.Message{rejected, readMsg}, 1) {
		t.Fatal("rejected progress-gated tool before nonzero boundary must be ignored")
	}
	if !ProgressGatedToolAttemptedSinceBoundary([]api.Message{readMsg, rejected}, 1) {
		t.Fatal("rejected progress-gated tool at nonzero boundary must count as attempted")
	}
	if ProgressGatedToolAttemptedSinceBoundary([]api.Message{rejected, readMsg, rejected}, 3) {
		t.Fatal("boundary past end of history must not report an attempt")
	}
}

func TestInitProgressGatedTools_loadsCatalog(t *testing.T) {
	if err := InitProgressGatedTools(); err != nil {
		t.Fatalf("InitProgressGatedTools: %v", err)
	}
	if !IsProgressGatedTool("workers.insert") {
		t.Fatal("catalog must include workers.insert")
	}
	if IsProgressGatedTool("web_search") {
		t.Fatal("catalog must not include web_search")
	}
	order := GatedToolOrder()
	if len(order) == 0 || order[0] != "restore_version" {
		t.Fatalf("GatedToolOrder = %v, want non-empty starting with restore_version", order)
	}
}
