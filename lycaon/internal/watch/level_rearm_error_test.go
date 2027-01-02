package watch

import (
	"context"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watchkind"
)

func TestEvaluateLevelConditionReportsRearmFailureThenFiresOnceOnRecovery(t *testing.T) {
	t.Parallel()
	store, _, _, owner := openTestWatchStore(t)
	ctx := t.Context()

	rec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "overlay_promote_pending"}},
	})
	testutil.FailErr(t, "Register", err)

	// First satisfied event fires episode 1 and disarms the level condition.
	claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                  watchkind.WorkerEventState,
		OverlayPromotePending: true,
	})
	testutil.FailErr(t, "first satisfied event", err)
	if !claimed {
		t.Fatal("first satisfied event was not claimed")
	}

	// Simulate a transient write failure during re-arm via a canceled context.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.RecordWorkerEvent(canceledCtx, owner.SessionID, WorkerWatchEvent{
		Kind:                  watchkind.WorkerEventState,
		OverlayPromotePending: false,
	})
	if err == nil {
		t.Fatal("RecordWorkerEvent returned nil error when re-arm cursor write failed; want error")
	}

	// Also verify evaluateLevelCondition directly propagates cursor re-arm failure.
	reg := Registration{
		WatchID: rec.WatchID,
		Cursors: map[string]string{
			levelArmedCursorKey("overlay_promote_pending", 0): "false",
		},
	}
	if _, err := evaluateLevelCondition(store, canceledCtx, reg, 0, "overlay_promote_pending", false); err == nil {
		t.Fatal("evaluateLevelCondition returned nil error on failed cursor re-arm write; want error")
	}

	// Retry the unsatisfied transition with a healthy context to re-arm, then fire once.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                  watchkind.WorkerEventState,
		OverlayPromotePending: false,
	})
	testutil.FailErr(t, "re-arm retry", err)
	if claimed {
		t.Fatal("unsatisfied re-arm event unexpectedly claimed a match")
	}

	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                  watchkind.WorkerEventState,
		OverlayPromotePending: true,
	})
	testutil.FailErr(t, "post-recovery satisfied event", err)
	if !claimed {
		t.Fatal("post-recovery satisfied event was not claimed")
	}

	// Duplicate satisfied event while disarmed must not fire a second match.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                  watchkind.WorkerEventState,
		OverlayPromotePending: true,
	})
	testutil.FailErr(t, "duplicate satisfied event", err)
	if claimed {
		t.Fatal("duplicate satisfied event fired while disarmed")
	}
}
