package watch

import (
	"context"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvaluateLevelConditionReturnsErrorOnCursorRearmFailure(t *testing.T) {
	t.Parallel()
	store, _, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	rec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
	})
	testutil.FailErr(t, "Register", err)

	reg := Registration{
		WatchID: rec.WatchID,
		Cursors: map[string]string{
			levelArmedCursorKey("all_workers_idle", 0): "false",
		},
	}

	// Close the DB so updateWatchCursor fails during re-arming.
	testutil.FailErr(t, "Close DB", database.Close())

	_, err = evaluateLevelCondition(store, ctx, reg, 0, "all_workers_idle", false)
	if err == nil {
		t.Fatal("evaluateLevelCondition returned nil error when cursor re-arm write failed; want error")
	}
}

func TestCancelReturnsErrorAndSuppressesWakeWhenStopCheckFails(t *testing.T) {
	t.Parallel()
	store, _, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	rec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stop-check"}}},
	})
	testutil.FailErr(t, "Register", err)

	// Drop session_stop_fences so IsSessionStopped fails after tx.Commit in Cancel.
	_, err = database.ExecContext(ctx, `DROP TABLE session_stop_fences`)
	testutil.FailErr(t, "drop session_stop_fences", err)

	woke := 0
	store.SetLeaseWakeHandler(func(_ context.Context, _ awaitstore.Lease, _ awaitstore.Condition) {
		woke++
	})

	_, err = store.Cancel(ctx, owner, rec.Handle)
	if err == nil {
		t.Fatal("Cancel returned nil error when IsSessionStopped failed; want error")
	}
	if woke != 0 {
		t.Fatalf("Cancel woke %d leases despite failed IsSessionStopped check; want 0", woke)
	}
}

func TestRetireOwnerReturnsErrorWhenStopCheckFails(t *testing.T) {
	t.Parallel()
	store, _, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	_, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-retire-stop-check"}}},
	})
	testutil.FailErr(t, "Register", err)

	_, err = database.ExecContext(ctx, `DROP TABLE session_stop_fences`)
	testutil.FailErr(t, "drop session_stop_fences", err)

	if err := store.RetireOwner(ctx, owner); err == nil {
		t.Fatal("RetireOwner returned nil error when IsSessionStopped failed; want error")
	}
}
