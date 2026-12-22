package tools_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
)

func TestTurnReachPreservesSessionAreaAuthority(t *testing.T) {
	t.Parallel()

	outDir := t.TempDir()
	scratchDir := t.TempDir()

	// Callable python with neither session root mounted cannot read output or scratch.
	tcNone := tools.ToolContext{
		Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{"python"}},
	}
	reachNone := tools.TurnReach(tcNone)
	if reachNone.CanReadOutputFile() || reachNone.CanReadScratchFile() {
		t.Fatalf("unmounted areas: CanReadOutputFile=%t CanReadScratchFile=%t, want false/false",
			reachNone.CanReadOutputFile(), reachNone.CanReadScratchFile())
	}

	// Output-only mounted: CanReadOutputFile=true, CanReadScratchFile=false.
	tcOutOnly := tools.ToolContext{
		Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{"python"}},
		Host: tools.InvocationHost{SessionOutputDir: outDir},
	}
	reachOutOnly := tools.TurnReach(tcOutOnly)
	if !reachOutOnly.CanReadOutputFile() || reachOutOnly.CanReadScratchFile() {
		t.Fatalf("output-only: CanReadOutputFile=%t CanReadScratchFile=%t, want true/false",
			reachOutOnly.CanReadOutputFile(), reachOutOnly.CanReadScratchFile())
	}

	// Both mounted: both readable.
	tcBoth := tools.ToolContext{
		Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{"python"}},
		Host: tools.InvocationHost{SessionOutputDir: outDir, SessionScratchDir: scratchDir},
	}
	reachBoth := tools.TurnReach(tcBoth)
	if !reachBoth.CanReadOutputFile() || !reachBoth.CanReadScratchFile() {
		t.Fatalf("both mounted: CanReadOutputFile=%t CanReadScratchFile=%t, want true/true",
			reachBoth.CanReadOutputFile(), reachBoth.CanReadScratchFile())
	}
}
