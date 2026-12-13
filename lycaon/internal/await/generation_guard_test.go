package await_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func bumpParentGen(t *testing.T, database *db.Store, parentID string) int64 {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "BeginTx", err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), `INSERT INTO worker_parent_generations (parent_session_id, generation)
		VALUES (?, 1)
		ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1`,
		parentID)
	testutil.FailErr(t, "bump worker_parent_generations", err)
	gen, err := workerrecords.ParentGenerationFromTx(t.Context(), tx, parentID)
	testutil.FailErr(t, "ParentGenerationFromTx", err)
	testutil.FailErr(t, "Commit", tx.Commit())
	return gen
}

func TestArmIfGenerationMatchesAndRejectsStale(t *testing.T) {
	database := testdbfixture.Open(t, "await_gen_guard.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	store := &await.Store{DB: database}
	ctx := t.Context()

	// Initial generation is 0 when no row exists yet.
	lease, err := store.ArmIfGeneration(ctx, await.Lease{
		SessionID:  "parent-1",
		ProjectID:  testdbseed.DefaultProjectID,
		ProfileID:  "coordinator",
		Deadline:   time.Now().UTC().Add(5 * time.Minute),
		Conditions: []await.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait for set",
	}, await.ParentGenerationGuard{ParentSessionID: "parent-1", Expected: 0})
	testutil.FailErr(t, "ArmIfGeneration initial", err)
	if lease.ID == "" {
		t.Fatal("expected armed lease ID")
	}

	// Advance parent generation to 1; arming with stale Expected=0 must roll back.
	gen := bumpParentGen(t, database, "parent-1")
	if gen != 1 {
		t.Fatalf("generation = %d, want 1", gen)
	}
	_, err = store.ArmIfGeneration(ctx, await.Lease{
		SessionID:  "parent-1",
		ProjectID:  testdbseed.DefaultProjectID,
		ProfileID:  "coordinator",
		Deadline:   time.Now().UTC().Add(5 * time.Minute),
		Conditions: []await.Condition{{Kind: "all_workers_idle"}},
		Reason:     "stale arm",
	}, await.ParentGenerationGuard{ParentSessionID: "parent-1", Expected: 0})
	if !errors.Is(err, await.ErrGenerationMismatch) {
		t.Fatalf("err = %v, want ErrGenerationMismatch", err)
	}

	// Original lease must remain armed (rollback preserved it).
	active, ok, err := store.ForSession(ctx, "parent-1")
	testutil.FailErr(t, "ForSession", err)
	if !ok || active.ID != lease.ID {
		t.Fatalf("active lease = (%v, %q), want original %q", ok, active.ID, lease.ID)
	}
}

func TestVerifyParentGenerationMatchesAndDetectsChange(t *testing.T) {
	database := testdbfixture.Open(t, "await_verify_gen.db")
	testdbseed.InsertSession(t, database, "parent-v", testdbseed.DefaultProjectID)
	store := &await.Store{DB: database}
	ctx := t.Context()

	err := store.VerifyParentGeneration(ctx, await.ParentGenerationGuard{ParentSessionID: "parent-v", Expected: 0})
	testutil.FailErr(t, "VerifyParentGeneration initial", err)

	gen := bumpParentGen(t, database, "parent-v")
	if err := store.VerifyParentGeneration(ctx, await.ParentGenerationGuard{
		ParentSessionID: "parent-v",
		Expected:        0,
	}); !errors.Is(err, await.ErrGenerationMismatch) {
		t.Fatalf("stale VerifyParentGeneration = %v, want ErrGenerationMismatch", err)
	}
	testutil.FailErr(t, "VerifyParentGeneration current", store.VerifyParentGeneration(ctx, await.ParentGenerationGuard{
		ParentSessionID: "parent-v",
		Expected:        gen,
	}))
}

func TestSettleLeaseIfGenerationMatchesAndRejectsStale(t *testing.T) {
	database := testdbfixture.Open(t, "await_gen_guard.db")
	testdbseed.InsertSession(t, database, "parent-2", testdbseed.DefaultProjectID)
	store := &await.Store{DB: database}
	ctx := t.Context()

	gen := bumpParentGen(t, database, "parent-2")
	lease, err := store.ArmIfGeneration(ctx, await.Lease{
		SessionID:  "parent-2",
		ProjectID:  testdbseed.DefaultProjectID,
		ProfileID:  "coordinator",
		Deadline:   time.Now().UTC().Add(5 * time.Minute),
		Conditions: []await.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait for set",
	}, await.ParentGenerationGuard{ParentSessionID: "parent-2", Expected: gen})
	testutil.FailErr(t, "ArmIfGeneration", err)

	// New worker mutation bumps generation to gen+1.
	gen2 := bumpParentGen(t, database, "parent-2")

	// Stale publisher attempts to settle using old gen -> must fail with ErrGenerationMismatch.
	won, err := store.SettleLeaseIfGeneration(ctx, lease.ID, "resolved", await.Condition{
		Kind: "all_workers_idle", Outcome: "satisfied",
	}, await.ParentGenerationGuard{ParentSessionID: "parent-2", Expected: gen})
	if !errors.Is(err, await.ErrGenerationMismatch) || won {
		t.Fatalf("stale settle = (won=%v, err=%v), want (false, ErrGenerationMismatch)", won, err)
	}

	// Lease must still be armed.
	active, ok, err := store.ForSession(ctx, "parent-2")
	testutil.FailErr(t, "ForSession after stale settle", err)
	if !ok || active.ID != lease.ID {
		t.Fatalf("expected lease %q to stay armed", lease.ID)
	}

	// Fresh publisher with gen2 settles cleanly.
	won, err = store.SettleLeaseIfGeneration(ctx, lease.ID, "resolved", await.Condition{
		Kind: "all_workers_idle", Outcome: "satisfied",
	}, await.ParentGenerationGuard{ParentSessionID: "parent-2", Expected: gen2})
	testutil.FailErr(t, "SettleLeaseIfGeneration fresh", err)
	if !won {
		t.Fatal("expected fresh settle to win")
	}
}

func TestSettleLeaseIfGenerationConcurrentPublishersSingleWinner(t *testing.T) {
	database := testdbfixture.Open(t, "await_gen_guard.db")
	testdbseed.InsertSession(t, database, "parent-race", testdbseed.DefaultProjectID)
	store := &await.Store{DB: database}
	ctx := t.Context()

	gen := bumpParentGen(t, database, "parent-race")
	lease, err := store.ArmIfGeneration(ctx, await.Lease{
		SessionID:  "parent-race",
		ProjectID:  testdbseed.DefaultProjectID,
		ProfileID:  "coordinator",
		Deadline:   time.Now().UTC().Add(5 * time.Minute),
		Conditions: []await.Condition{{Kind: "all_workers_idle"}},
		Reason:     "concurrent settlement",
	}, await.ParentGenerationGuard{ParentSessionID: "parent-race", Expected: gen})
	testutil.FailErr(t, "ArmIfGeneration", err)

	const publishers = 6
	start := make(chan struct{})
	var winners atomic.Int32
	var errs atomic.Int32
	var wg sync.WaitGroup
	wg.Add(publishers)
	for i := range publishers {
		go func(idx int) {
			defer wg.Done()
			<-start
			won, sErr := store.SettleLeaseIfGeneration(context.Background(), lease.ID, "resolved", await.Condition{
				Kind:    "all_workers_idle",
				Outcome: "satisfied",
			}, await.ParentGenerationGuard{ParentSessionID: "parent-race", Expected: gen})
			if sErr != nil {
				errs.Add(1)
				return
			}
			if won {
				winners.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := errs.Load(); got != 0 {
		t.Fatalf("unexpected settlement errors = %d, want 0", got)
	}
	if got := winners.Load(); got != 1 {
		t.Fatalf("winners = %d, want exactly 1", got)
	}
}
