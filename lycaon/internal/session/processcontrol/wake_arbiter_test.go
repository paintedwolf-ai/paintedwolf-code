package processcontrol

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
)

func TestProcessPresentationArbiterFailsClosedOnDBErrorAndDeduplicates(t *testing.T) {
	ctx := t.Context()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))

	database := testdbfixture.Open(t, "process-arbiter.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)

	f := &completionFixture{waiting: true}
	svc := New(database, f, f, f, f)
	svc.SetLoop(f, f)

	// 1. Direct wait claims and delivers once; duplicate completion callback is denied.
	comp := bgprocess.Completion{
		SessionID:  "session",
		Handle:     "handle",
		OriginTool: "command",
		RunID:      "run-arb-1",
		ToolCallID: "call-1",
		ExitCode:   0,
		FinishedAt: time.Now().UTC(),
	}
	svc.HandleCommandCompletion(ctx, comp)
	if len(f.wakes) != 1 {
		t.Fatalf("wakes after first completion = %d, want 1", len(f.wakes))
	}
	svc.HandleCommandCompletion(ctx, comp)
	if len(f.wakes) != 1 {
		t.Fatalf("wakes after duplicate completion = %d, want 1", len(f.wakes))
	}

	// 2. Database failure fails CLOSED (returns false, never bypasses arbitration).
	testutil.FailErr(t, "close db", database.Close())
	if svc.arbitrateProcessPresentation(ctx, "session", "run-closed", questionledgers.ClaimantHostPlan, string(watch.ClaimDirectWait), "direct_wait:handle", true) {
		t.Fatal("arbitrateProcessPresentation returned true on closed DB; expected fail-closed false")
	}
	if svc.claimDirectProcessWait(ctx, "session", "run-closed", "handle", watch.ProcessCompletionFact{OccurrenceID: "run-closed", Handle: "handle"}) {
		t.Fatal("claimDirectProcessWait returned true on closed DB; expected fail-closed false")
	}
}
