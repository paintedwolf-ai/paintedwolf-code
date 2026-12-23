package questionledgers_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Recovery runs while the host is live. It never takes a claim from a delivery
// still in hand, and takes over once that delivery has let go without one.
func TestRecoveryLeavesALiveDeliveryItsClaim(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "task-presenter.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	presenter := questionledgers.NewTaskPresenter(database, nil)
	for _, kind := range []questionledgers.TaskPresentationKind{
		questionledgers.TaskPresentationScanDone, questionledgers.TaskPresentationWorkerTerminal, questionledgers.TaskPresentationWorkerLeg,
	} {
		first, done, err := presenter.Claim(ctx, kind, "one", "coord")
		testutil.FailErr(t, "claim", err)
		if first == nil {
			t.Fatalf("%s: first claim refused", kind)
		}
		pending := questionledgers.PendingPresentation{
			OccurrenceKey: first.OccurrenceKey, DestinationSessionID: "coord",
			ClaimantKind: first.ClaimantKind, ClaimantID: first.ClaimantID, ReceiptID: first.ClaimantID,
		}
		if during, _, err := presenter.Reclaim(ctx, pending); err != nil || during != nil {
			t.Fatalf("%s: recovery during delivery = %+v, %v", kind, during, err)
		}
		done()
		after, release, err := presenter.Reclaim(ctx, pending)
		testutil.FailErr(t, "reclaim", err)
		if after == nil || after.ArbitrationID != first.ArbitrationID || after.ClaimantID != first.ClaimantID || after.ClaimGeneration != first.ClaimGeneration+1 {
			t.Fatalf("%s: recovery after delivery = %+v, first %+v", kind, after, first)
		}
		release()
	}
}
