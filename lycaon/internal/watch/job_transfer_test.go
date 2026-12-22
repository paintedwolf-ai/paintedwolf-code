package watch

import (
	"context"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func seedWorkerJobForWatch(t *testing.T, database db.Handle, childSessionID, jobID string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, child_session_id, agent_type, prompt, brief, created_at)
		VALUES (?, ?, ?, 'implementer', 'work', 'work', '2026-12-21T12:00:00Z')`,
		jobID, testdbseed.DefaultProjectID, childSessionID)
	testutil.FailErr(t, "insert worker job "+jobID, err)
}

func recordFileChangeMatch(t *testing.T, store *Store, watchID, occID, path, pos string) {
	t.Helper()
	var cursors map[string]string
	if pos != "" {
		cursors = map[string]string{"pos": pos}
	}
	var evidence map[string]any
	if path != "" {
		evidence = map[string]any{"path": path}
	}
	_, inserted, err := store.RecordMatch(t.Context(), watchID, MatchInput{
		SourceKind:   "file_change",
		OccurrenceID: occID,
		Outcome:      "changed",
		Evidence:     evidence,
	}, cursors)
	testutil.FailErr(t, "record match "+occID, err)
	if !inserted {
		t.Fatalf("expected match %s inserted", occID)
	}
}

func parkRound1Wait(t *testing.T, store *Store, owner Owner, handle, leaseID, toolCallID string, deadline time.Time) {
	t.Helper()
	parked, err := store.SelectOrPark(t.Context(), SelectRequest{
		Owner:     owner,
		Handles:   []string{handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{
			ID:          leaseID,
			SessionID:   owner.SessionID,
			WorkerJobID: owner.WorkerJobID,
			ProjectID:   owner.ProjectID,
			ToolCallID:  toolCallID,
			ProfileID:   "implementer",
			Deadline:    deadline,
		},
	})
	testutil.FailErr(t, "park wait "+leaseID, err)
	if !parked.Parked {
		t.Fatalf("expected wait %s to park", leaseID)
	}
}

func TestTransferJobWatchesAcrossThreeRoundsNoGapAndExactOnce(t *testing.T) {
	store, clock, database, coordOwner := openTestWatchStore(t)
	workerSessID := "worker-sess-i33"
	testdbseed.InsertChildSession(t, database, workerSessID, coordOwner.SessionID)
	for _, jobID := range []string{"job-r1", "job-r2", "job-r3"} {
		seedWorkerJobForWatch(t, database, workerSessID, jobID)
	}

	r1Owner := Owner{Kind: OwnerJob, ProjectID: coordOwner.ProjectID, SessionID: workerSessID, WorkerJobID: "job-r1"}
	r2Owner := Owner{Kind: OwnerJob, ProjectID: coordOwner.ProjectID, SessionID: workerSessID, WorkerJobID: "job-r2"}
	r3Owner := Owner{Kind: OwnerJob, ProjectID: coordOwner.ProjectID, SessionID: workerSessID, WorkerJobID: "job-r3"}

	expiry := clock.Now().Add(2 * time.Hour).UTC()
	subReceipt, err := store.Register(t.Context(), RegisterRequest{
		Owner:      r1Owner,
		Delivery:   DeliveryCollect,
		Repeat:     true,
		ExpiresAt:  expiry,
		Cursors:    map[string]string{"pos": "v0"},
		Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "src"}},
	})
	testutil.FailErr(t, "register round 1 subscription", err)

	// Register a derived process handle and an explicit process_output watch in round 1.
	derived, err := store.HandoffDerivedCommand(t.Context(), r1Owner, Authority{}, "cmd-r1", 0)
	testutil.FailErr(t, "handoff derived command", err)
	procOut, err := store.Register(t.Context(), RegisterRequest{
		Owner:      r1Owner,
		Delivery:   DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "process_output", Handles: []string{"cmd-r1"}}},
	})
	testutil.FailErr(t, "register process_output watch", err)

	// Park blocking waits and record matches in round 1.
	parkRound1Wait(t, store, r1Owner, subReceipt.Handle, "lease-r1", "tc-wait-r1", clock.Now().Add(10*time.Minute))
	recordFileChangeMatch(t, store, subReceipt.WatchID, "occ-r1-1", "src/a.go", "v1")
	parkRound1Wait(t, store, r1Owner, subReceipt.Handle, "lease-r1-armed", "tc-wait-r1-2", clock.Now().Add(10*time.Minute))
	recordFileChangeMatch(t, store, subReceipt.WatchID, "occ-boundary-2", "src/b.go", "v2")

	// Arm a blocking wait on a timer-like condition to verify cancellation during transfer.
	_, err = database.ExecContext(t.Context(), `INSERT INTO wait_leases
		(id, session_id, project_id, worker_job_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
		VALUES ('lease-r1-blocking', ?, ?, 'job-r1', 'tc-block-r1', 'implementer', 'armed', 0, '[]', '2026-12-21T12:00:00Z', '2026-12-21T12:00:00Z')`,
		workerSessID, coordOwner.ProjectID)
	testutil.FailErr(t, "insert armed blocking wait", err)

	verifyRound1To2Transfer(t, store, database, workerSessID, subReceipt, []string{derived.WatchHandle, procOut.Handle}, expiry)
	verifyRound2And3DeliveryAndRetire(t, store, workerSessID, subReceipt, r1Owner, r2Owner, r3Owner)
}

func verifyRound1To2Transfer(t *testing.T, store *Store, database db.Handle, workerSessID string, subReceipt RegisterReceipt, processHandles []string, expiry time.Time) {
	t.Helper()
	xfer12, err := store.TransferJobWatches(t.Context(), workerSessID, "job-r1", "job-r2")
	testutil.FailErr(t, "transfer round 1 -> round 2", err)
	if len(xfer12.CarriedHandles) != 1 || xfer12.CarriedHandles[0] != subReceipt.Handle {
		t.Fatalf("expected carried handle [%s], got %+v", subReceipt.Handle, xfer12.CarriedHandles)
	}
	if len(xfer12.RetiredHandles) != 2 {
		t.Fatalf("expected 2 process-bound watches retired, got %+v", xfer12.RetiredHandles)
	}
	if xfer12.CanceledLeases != 1 {
		t.Fatalf("expected 1 armed blocking wait canceled, got %d", xfer12.CanceledLeases)
	}

	var leaseStatus string
	testutil.FailErr(t, "query canceled lease", database.QueryRowContext(t.Context(),
		`SELECT status FROM wait_leases WHERE id = 'lease-r1-blocking'`).Scan(&leaseStatus))
	if leaseStatus != "canceled" {
		t.Fatalf("expected round 1 blocking wait canceled, got %q", leaseStatus)
	}
	var armedInR2 int
	testutil.FailErr(t, "count armed leases", database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM wait_leases WHERE session_id = ? AND status = 'armed'`, workerSessID).Scan(&armedInR2))
	if armedInR2 != 0 {
		t.Fatalf("expected 0 armed waits in round 2, got %d", armedInR2)
	}

	for _, h := range processHandles {
		reg, gErr := GetSessionAgentWatch(t.Context(), store, workerSessID, h)
		testutil.FailErr(t, "load retired process watch "+h, gErr)
		if reg.Lifecycle.State != StateTerminal || reg.Lifecycle.Outcome != OutcomeCanceled {
			t.Fatalf("expected process watch %s terminal/canceled, got %s/%s", h, reg.Lifecycle.State, reg.Lifecycle.Outcome)
		}
	}

	carriedReg, err := GetSessionAgentWatch(t.Context(), store, workerSessID, subReceipt.Handle)
	testutil.FailErr(t, "load carried watch", err)
	if carriedReg.WatchID != subReceipt.WatchID || carriedReg.Owner.WorkerJobID != "job-r2" {
		t.Fatalf("unexpected carried watch identity/owner: %+v", carriedReg)
	}
	if carriedReg.Cursors["pos"] != "v2" {
		t.Fatalf("expected cursor pos=v2, got %+v", carriedReg.Cursors)
	}
	if !carriedReg.Lifecycle.ExpiresAt.Equal(expiry) || carriedReg.Lifecycle.Delivery != DeliveryCollect || !carriedReg.Lifecycle.Repeat {
		t.Fatalf("expected expiry/delivery/repeat preserved, got %+v", carriedReg.Lifecycle)
	}
}

func verifyRound2And3DeliveryAndRetire(t *testing.T, store *Store, workerSessID string, subReceipt RegisterReceipt, r1Owner, r2Owner, r3Owner Owner) {
	t.Helper()
	recordFileChangeMatch(t, store, subReceipt.WatchID, "occ-r2-3", "src/c.go", "v3")

	batchR2, hasR2, err := ReserveCollectBatch(t.Context(), store, r2Owner, "req-r2-1")
	testutil.FailErr(t, "reserve collect batch round 2", err)
	if !hasR2 || len(batchR2.Matches) != 1 || batchR2.Matches[0].OccurrenceID != "occ-r2-3" {
		t.Fatalf("expected round 2 batch with occ-r2-3, got has=%v matches=%+v", hasR2, batchR2.Matches)
	}
	testutil.FailErr(t, "commit collect batch round 2", CommitCollectBatch(t.Context(), store, workerSessID, batchR2.DeliveryID))

	_, hasR2Again, err := ReserveCollectBatch(t.Context(), store, r2Owner, "req-r2-2")
	testutil.FailErr(t, "reserve second collect batch round 2", err)
	if hasR2Again {
		t.Fatal("expected no duplicate delivery in round 2")
	}

	recordFileChangeMatch(t, store, subReceipt.WatchID, "occ-r2-pending-4", "src/d.go", "v4")

	xfer23, err := store.TransferJobWatches(t.Context(), workerSessID, "job-r2", "job-r3")
	testutil.FailErr(t, "transfer round 2 -> round 3", err)
	if len(xfer23.CarriedHandles) != 1 || xfer23.CarriedHandles[0] != subReceipt.Handle {
		t.Fatalf("expected carried handle in round 3, got %+v", xfer23)
	}
	xfer23Retry, err := store.TransferJobWatches(t.Context(), workerSessID, "job-r2", "job-r3")
	testutil.FailErr(t, "idempotent transfer retry", err)
	if len(xfer23Retry.CarriedHandles) != 0 {
		t.Fatalf("expected idempotent retry to transfer 0 handles, got %+v", xfer23Retry)
	}

	recordFileChangeMatch(t, store, subReceipt.WatchID, "occ-r3-5", "src/e.go", "v5")

	batchR3, hasR3, err := ReserveCollectBatch(t.Context(), store, r3Owner, "req-r3-1")
	testutil.FailErr(t, "reserve collect batch round 3", err)
	if !hasR3 || len(batchR3.Matches) != 2 {
		t.Fatalf("expected 2 matches in round 3, got has=%v matches=%+v", hasR3, batchR3.Matches)
	}
	if batchR3.Matches[0].OccurrenceID != "occ-r2-pending-4" || batchR3.Matches[1].OccurrenceID != "occ-r3-5" {
		t.Fatalf("unexpected match order in round 3: %+v", batchR3.Matches)
	}
	testutil.FailErr(t, "commit collect batch round 3", CommitCollectBatch(t.Context(), store, workerSessID, batchR3.DeliveryID))

	r3Handles, err := store.LiveSubscriptionHandles(t.Context(), r3Owner)
	testutil.FailErr(t, "live handles round 3", err)
	if len(r3Handles) != 1 || r3Handles[0] != subReceipt.Handle {
		t.Fatalf("expected live handles [%s], got %+v", subReceipt.Handle, r3Handles)
	}

	testutil.FailErr(t, "retire round 3", store.RetireOwner(t.Context(), r3Owner))
	r3After, err := store.LiveSubscriptionHandles(t.Context(), r3Owner)
	testutil.FailErr(t, "live handles after retire", err)
	if len(r3After) != 0 {
		t.Fatalf("expected 0 live handles after retire, got %+v", r3After)
	}
	for _, owner := range []Owner{r1Owner, r2Owner, r3Owner} {
		actionable, aErr := HasActionableWatches(t.Context(), store, owner)
		testutil.FailErr(t, "has actionable watches", aErr)
		if actionable {
			t.Fatalf("expected no actionable watches for %s after final retirement", owner.WorkerJobID)
		}
	}
	_, lateInserted, err := store.RecordMatch(t.Context(), subReceipt.WatchID, MatchInput{
		SourceKind:   "file_change",
		OccurrenceID: "occ-after-retire",
		Outcome:      "changed",
	}, nil)
	testutil.FailErr(t, "record match after retire", err)
	if lateInserted {
		t.Fatal("expected match after final retirement to be ignored")
	}
}

func TestTransferJobWatchesRevokesDisallowedAuthority(t *testing.T) {
	store, _, database, coordOwner := openTestWatchStore(t)
	workerSessID := "worker-sess-auth"
	testdbseed.InsertChildSession(t, database, workerSessID, coordOwner.SessionID)
	seedWorkerJobForWatch(t, database, workerSessID, "job-a1")
	seedWorkerJobForWatch(t, database, workerSessID, "job-a2")

	r1Owner := Owner{Kind: OwnerJob, ProjectID: coordOwner.ProjectID, SessionID: workerSessID, WorkerJobID: "job-a1"}
	r2Owner := Owner{Kind: OwnerJob, ProjectID: coordOwner.ProjectID, SessionID: workerSessID, WorkerJobID: "job-a2"}

	keepRec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      r1Owner,
		Delivery:   DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "allowed"}},
	})
	testutil.FailErr(t, "register allowed watch", err)

	denyRec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      r1Owner,
		Delivery:   DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "restricted"}},
	})
	testutil.FailErr(t, "register restricted watch", err)

	// Record a pending match on the soon-to-be-revoked watch before transfer.
	_, inserted, err := store.RecordMatch(t.Context(), denyRec.WatchID, MatchInput{
		SourceKind:   "file_change",
		OccurrenceID: "occ-denied-pending",
		Outcome:      "changed",
		Evidence:     map[string]any{"path": "restricted/secret.go"},
	}, nil)
	testutil.FailErr(t, "record pending match on denied watch", err)
	if !inserted {
		t.Fatal("expected pending match inserted")
	}

	store.SetAuthorityChecker(func(_ context.Context, reg Registration) (bool, string) {
		if reg.Owner.WorkerJobID == "job-a2" && len(reg.Conditions) > 0 && reg.Conditions[0].Path == "restricted" {
			return false, "SCOPE_NARROWED"
		}
		return true, ""
	})

	receipt, err := store.TransferJobWatches(t.Context(), workerSessID, "job-a1", "job-a2")
	testutil.FailErr(t, "transfer with narrowed authority", err)
	if len(receipt.CarriedHandles) != 1 || receipt.CarriedHandles[0] != keepRec.Handle {
		t.Fatalf("expected carried [%s], got %+v", keepRec.Handle, receipt.CarriedHandles)
	}
	if len(receipt.RevokedHandles) != 1 || receipt.RevokedHandles[0] != denyRec.Handle {
		t.Fatalf("expected revoked [%s], got %+v", denyRec.Handle, receipt.RevokedHandles)
	}

	// Revoked watch is terminal with typed reason and delivers nothing further.
	revokedReg, err := GetSessionAgentWatch(t.Context(), store, workerSessID, denyRec.Handle)
	testutil.FailErr(t, "load revoked watch", err)
	if revokedReg.Lifecycle.State != StateTerminal ||
		revokedReg.Lifecycle.Outcome != OutcomeSourceLost ||
		revokedReg.Lifecycle.StateReason != stateReasonOwnerAccessRevoked ||
		!revokedReg.Lifecycle.SlotReleased {
		t.Fatalf("unexpected revoked watch lifecycle: %+v", revokedReg.Lifecycle)
	}

	_, hasBatch, err := ReserveCollectBatch(t.Context(), store, r2Owner, "req-a2-1")
	testutil.FailErr(t, "collect round 2 after revocation", err)
	if hasBatch {
		t.Fatal("expected revoked watch pending match NOT to be delivered to round 2")
	}

	_, lateInserted, err := store.RecordMatch(t.Context(), denyRec.WatchID, MatchInput{
		SourceKind:   "file_change",
		OccurrenceID: "occ-after-revoke",
		Outcome:      "changed",
	}, nil)
	testutil.FailErr(t, "record match on revoked watch", err)
	if lateInserted {
		t.Fatal("expected revoked watch to accept no further matches")
	}
}

func TestTransferJobWatchesCarriesOneShotPendingMatchAndRetiresUnboundLeases(t *testing.T) {
	store, _, database, coordOwner := openTestWatchStore(t)
	workerSessID := "worker-sess-oneshot"
	testdbseed.InsertChildSession(t, database, workerSessID, coordOwner.SessionID)
	seedWorkerJobForWatch(t, database, workerSessID, "job-o1")
	seedWorkerJobForWatch(t, database, workerSessID, "job-o2")

	r1Owner := Owner{Kind: OwnerJob, ProjectID: coordOwner.ProjectID, SessionID: workerSessID, WorkerJobID: "job-o1"}
	r2Owner := Owner{Kind: OwnerJob, ProjectID: coordOwner.ProjectID, SessionID: workerSessID, WorkerJobID: "job-o2"}

	// One-shot subscription matches right before settlement, leaving an undelivered pending match.
	oneShot, err := store.Register(t.Context(), RegisterRequest{
		Owner:      r1Owner,
		Delivery:   DeliveryCollect,
		Repeat:     false,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "one.go"}},
	})
	testutil.FailErr(t, "register one-shot watch", err)
	_, inserted, err := store.RecordMatch(t.Context(), oneShot.WatchID, MatchInput{
		SourceKind:   "file_change",
		OccurrenceID: "occ-oneshot-1",
		Outcome:      "changed",
		Evidence:     map[string]any{"path": "one.go"},
	}, nil)
	testutil.FailErr(t, "record one-shot match", err)
	if !inserted {
		t.Fatal("expected one-shot match inserted")
	}

	receipt, err := store.TransferJobWatches(t.Context(), workerSessID, "job-o1", "job-o2")
	testutil.FailErr(t, "transfer one-shot with pending match", err)
	// Completed one-shot is not counted as still running, but its pending match reaches round 2.
	if len(receipt.CarriedHandles) != 0 {
		t.Fatalf("expected 0 live carried handles for completed one-shot, got %+v", receipt.CarriedHandles)
	}
	batch, hasBatch, err := ReserveCollectBatch(t.Context(), store, r2Owner, "req-o2-1")
	testutil.FailErr(t, "collect one-shot match in round 2", err)
	if !hasBatch || len(batch.Matches) != 1 || batch.Matches[0].OccurrenceID != "occ-oneshot-1" {
		t.Fatalf("expected one-shot pending match delivered in round 2, got has=%v matches=%+v", hasBatch, batch.Matches)
	}
	testutil.FailErr(t, "commit one-shot match in round 2", CommitCollectBatch(t.Context(), store, workerSessID, batch.DeliveryID))

	// RetireOwner cancels an armed blocking wait even when the job has no live watches.
	_, err = database.ExecContext(t.Context(), `INSERT INTO wait_leases
		(id, session_id, project_id, worker_job_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
		VALUES ('lease-o2-retire', ?, ?, 'job-o2', 'tc-retire-o2', 'implementer', 'armed', 0, '[]', '2026-12-21T12:00:00Z', '2026-12-21T12:00:00Z')`,
		workerSessID, coordOwner.ProjectID)
	testutil.FailErr(t, "insert armed wait for job-o2", err)
	testutil.FailErr(t, "retire job-o2", store.RetireOwner(t.Context(), r2Owner))

	var status string
	testutil.FailErr(t, "read canceled lease status", database.QueryRowContext(t.Context(),
		`SELECT status FROM wait_leases WHERE id = 'lease-o2-retire'`).Scan(&status))
	if status != "canceled" {
		t.Fatalf("expected lease-o2-retire canceled, got %q", status)
	}
}
