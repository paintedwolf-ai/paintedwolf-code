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

// The guidance that reports a finished command carries the claim it was
// granted, so its delivery settles that claim and no other.
func TestFinishedCommandGuidanceCarriesItsClaim(t *testing.T) {
	ctx := t.Context()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "process-claim.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	f := &completionFixture{}
	svc := New(database, f, f, f, f)
	svc.SetLoop(f, f)
	svc.SetWatches(watch.NewStore(database, nil))
	for _, run := range []string{"run-1", ""} {
		svc.HandleCommandCompletion(ctx, bgprocess.Completion{
			SessionID: "session", Handle: "server", OriginTool: "command", RunID: run, FinishedAt: time.Now().UTC(),
		})
	}
	if len(f.envelopes) != 2 {
		t.Fatalf("guidance = %+v, want one for each run", f.envelopes)
	}
	for _, env := range f.envelopes {
		claim := env.PresentationClaim
		if claim == nil {
			t.Fatalf("guidance for %s carries no claim", env.Subject)
		}
		var key, state string
		testutil.FailErr(t, "read claim", database.QueryRowContext(ctx, `
			SELECT occurrence_key, state FROM presentation_arbitrations WHERE arbitration_id = ? AND claim_generation = ?`,
			claim.ArbitrationID, claim.ClaimGeneration).Scan(&key, &state))
		if key != claim.OccurrenceKey || state != "reserved" {
			t.Fatalf("carried %+v, stored %q %s", claim, key, state)
		}
	}
}
