package oar

import (
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A rule after a tool call needs a fact of its own to speak: the host evaluates
// them all after every call, most of which leave nothing to say.
func TestShippedRulesAreSilentAfterAPlainResult(t *testing.T) {
	pipeline := NewGuardPipeline(loadStockRules(t), testLoader(t), NewCounterStore())
	pipeline.EnableAnchor(AnchorToolPost)
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "native tools", err)
	evaluated := 0
	for _, tool := range manifest.AllTools() {
		gc := NewGuardContext()
		gc.Session.SessionID = tool
		gc.ObserveToolCall(tool, nil)
		result, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPost, gc)
		testutil.FailErr(t, "evaluate "+tool, err)
		for _, entry := range result.Trace.Entries {
			evaluated++
			if entry.Outcome != TracePassed {
				t.Errorf("%s after %s with nothing to report: %s %s", entry.Rule, tool, entry.Outcome, entry.Error)
			}
		}
	}
	if evaluated == 0 {
		t.Fatal("no rule was evaluated")
	}
}
