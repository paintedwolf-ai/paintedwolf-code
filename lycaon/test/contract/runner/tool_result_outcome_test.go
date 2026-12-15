package contract

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Exercise the benchmark and installed controls with serialized application
// results, including a missing outcome and a status from a different domain.
func TestHarnessClassifiesSerializedToolResults(t *testing.T) {
	results := []any{
		api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: string(api.ToolResultOutcomeRejected)},
		api.ToolResult{Outcome: api.ToolResultOutcomeRejected},
		api.ToolResult{Outcome: api.ToolResultOutcomeError},
		api.ToolResult{Content: string(api.ToolResultOutcomeError)},
		map[string]any{"outcome": api.InvocationStatusInterrupted},
		map[string]any{"outcome": []api.ToolResultOutcome{api.ToolResultOutcomeRejected}},
	}
	payload, err := json.Marshal(results)
	testutil.FailErr(t, "encode tool results", err)
	cmd := exec.CommandContext(t.Context(), "python3", "-c", `
import json, sys
from scripts.harness.tool_outcomes import TOOL_RESULT_OUTCOMES, failed_tool_outcome
json.dump({
    "recognized": sorted(TOOL_RESULT_OUTCOMES),
    "failure": [failed_tool_outcome(result.get("outcome")) for result in json.load(sys.stdin)],
}, sys.stdout)
`)
	cmd.Dir = contractcheck.RepoRoot(t)
	cmd.Stdin = bytes.NewReader(payload)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("classify harness results: %v: %s", err, raw)
	}
	var got struct {
		Recognized []api.ToolResultOutcome
		Failure    []bool
	}
	testutil.FailErr(t, "read classifications", json.Unmarshal(raw, &got))
	want := []api.ToolResultOutcome{api.ToolResultOutcomeCompleted, api.ToolResultOutcomeError, api.ToolResultOutcomeRejected}
	slices.Sort(want)
	if !slices.Equal(got.Recognized, want) || !slices.Equal(got.Failure, []bool{false, true, true, false, false, false}) {
		t.Fatalf("tool result classifications = %+v, expected outcomes %v with only rejected and error marked failed", got, want)
	}
}
