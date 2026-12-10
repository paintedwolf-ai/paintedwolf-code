package oar

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Every compiled contract, and a tool outside the catalog under each name
// shape a class once matched by prefix, publishes exactly the class facts its
// catalog rows declare.
func TestToolClassFactsFollowCatalogDeclarations(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native tool manifest", err)
	var names []string
	for _, row := range cfg.ToolContractRows() {
		names = append(names, row.Tool)
	}
	names = append(names, "state_x", "handoff_x", "mcp__srv__state_x", "ext_handoff_x")
	for _, name := range names {
		declared := cfg.ToolClassesOf(name)
		contract, inCatalog := toolcontract.Lookup(name)
		gc := NewGuardContext()
		gc.Invocation.Tool = name
		gc.DeriveToolClassFacts()
		got := gc.Invocation
		want := map[string]bool{
			"task":       slices.Contains(declared, "task_dispatch"),
			"delegation": slices.Contains(declared, "delegation"),
			"python":     slices.Contains(declared, "python_execution"),
			"program":    slices.Contains(declared, "program_execution"),
			"state":      inCatalog && contract.Owner == "workflow_state",
			"handoff":    inCatalog && contract.Owner == "handoff",
			"chunkable":  inCatalog && contract.ChunkablePayload,
		}
		have := map[string]bool{
			"task": got.ToolIsTask, "delegation": got.ToolIsDelegation, "python": got.ToolIsPython,
			"program": got.ToolIsProgram, "state": got.ToolIsState, "handoff": got.ToolIsHandoff,
			"chunkable": got.ToolPayloadChunkable,
		}
		for fact, w := range want {
			if have[fact] != w {
				t.Errorf("%s: %s fact = %v, catalog declares %v", name, fact, have[fact], w)
			}
		}
	}
}
