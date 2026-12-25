package watch

import (
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every declared worker event kind settles the worker conditions exactly as
// its declared properties say.
func TestWorkerEventKindsSettleWorkerConditionsByDeclaredProperties(t *testing.T) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	events, err := enumvalues.Of[watchkind.WorkerEvent]()
	testutil.FailErr(t, "enumerate WorkerEvent", err)
	for _, kind := range events {
		for _, cond := range []string{"next_worker_done", "worker_failed"} {
			t.Run(string(kind)+"/"+cond, func(t *testing.T) {
				store, _, owner := openWW04ManualStore(t, base)
				_, err := store.Register(t.Context(), RegisterRequest{
					Owner:      owner,
					Repeat:     true,
					Delivery:   DeliveryCollect,
					Conditions: []awaitstore.Condition{{Kind: cond, Handles: []string{"scout"}}},
				})
				testutil.FailErr(t, "register", err)
				claimed, err := store.RecordWorkerEvent(t.Context(), owner.SessionID, WorkerWatchEvent{
					Kind:         kind,
					WorkerHandle: "scout",
					JobID:        "job-1",
					Outcome:      string(awaitstore.OutcomeFailed),
					Status:       string(api.WorkerSummaryStatusFailed),
				})
				testutil.FailErr(t, "record worker event", err)
				want := kind.SettlesNextWorkerDone()
				if cond == "worker_failed" {
					want = kind.ReportsFailure()
				}
				if claimed != want {
					t.Fatalf("claimed = %t, want %t", claimed, want)
				}
			})
		}
	}
}
