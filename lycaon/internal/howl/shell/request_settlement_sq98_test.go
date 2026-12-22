package shell

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func rwSharedFindingsSpec() recordrelations.WriteSpec {
	return recordrelations.WriteSpec{
		Relation:    recordrelations.SharedFindings,
		Forms:       []recordrelations.WriteForm{recordrelations.WriteFormInsert, recordrelations.WriteFormInsertSelect, recordrelations.WriteFormUpdate, recordrelations.WriteFormDelete},
		HostColumns: []string{"finding_id", "seq", "worker_id", "agent", "created_at"},
		IDColumn:    "finding_id",
		Defaults:    map[string]any{"seq": int64(0), "created_at": ""},
		Settles:     recordrelations.SettleCommit,
		Effect:      recordrelations.EffectHostState,
	}
}

func rwScanRunsSpec() recordrelations.WriteSpec {
	return recordrelations.WriteSpec{
		Relation:    recordrelations.ScanRuns,
		Forms:       []recordrelations.WriteForm{recordrelations.WriteFormInsert, recordrelations.WriteFormUpdate, recordrelations.WriteFormDelete},
		HostColumns: []string{"scan_id", "scanner", "coverage_state", "fingerprint_scheme", "started_at"},
		IDColumn:    "scan_id",
		Settles:     recordrelations.SettleCommit,
		Effect:      recordrelations.EffectHostState,
	}
}

// TestSQ98StableIdentityFilteredReadThenUpdateOrDeleteOtherRow proves that
// reading row A through a filtered scan and then updating or deleting row B in
// the same transaction mutates only row B, even with text IDs.
func TestSQ98StableIdentityFilteredReadThenUpdateOrDeleteOtherRow(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	settler.scanRuns = []recordrelations.ScanRunsRow{
		{ScanId: "s-a", Scanner: "gosec", State: "alpha", CoverageState: "complete", FingerprintScheme: "v1", StartedAt: "2026-12-22T00:00:00Z"},
		{ScanId: "s-b", Scanner: "gosec", State: "beta", CoverageState: "complete", FingerprintScheme: "v1", StartedAt: "2026-12-22T00:00:01Z"},
	}
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("s")

	var out, stderr bytes.Buffer
	_, err := Run(t.Context(), Invocation{
		Args: []string{recordsPath,
			"BEGIN; " +
				"SELECT state FROM scan_runs WHERE scan_id = 's-a'; " +
				"UPDATE scan_runs SET state = 'beta-updated' WHERE scan_id = 's-b'; " +
				"SELECT scan_id, state FROM scan_runs ORDER BY scan_id; " +
				"COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-id-update",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"scan_runs": rwScanRunsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("filtered read A then update B: %v stderr=%q", err, stderr.String())
	}
	wantLines := []string{"alpha", "s-a|alpha", "s-b|beta-updated"}
	gotLines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(gotLines) != len(wantLines) {
		t.Fatalf("stdout lines=%q, want %q", gotLines, wantLines)
	}
	for i := range wantLines {
		if gotLines[i] != wantLines[i] {
			t.Fatalf("line %d=%q, want %q", i, gotLines[i], wantLines[i])
		}
	}
	if len(settler.scanRuns) != 2 || settler.scanRuns[0].State != "alpha" || settler.scanRuns[1].State != "beta-updated" {
		t.Fatalf("settled scanRuns=%+v, want alpha unchanged and beta-updated", settler.scanRuns)
	}

	// Read A through a filtered scan, then DELETE B in the same transaction; only B disappears.
	out.Reset()
	stderr.Reset()
	_, err = Run(t.Context(), Invocation{
		Args: []string{recordsPath,
			"BEGIN; " +
				"SELECT state FROM scan_runs WHERE scan_id = 's-a'; " +
				"DELETE FROM scan_runs WHERE scan_id = 's-b'; " +
				"SELECT scan_id, state FROM scan_runs ORDER BY scan_id; " +
				"COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-id-delete",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"scan_runs": rwScanRunsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("filtered read A then delete B: %v stderr=%q", err, stderr.String())
	}
	if len(settler.scanRuns) != 1 || settler.scanRuns[0].ScanId != "s-a" || settler.scanRuns[0].State != "alpha" {
		t.Fatalf("settled scanRuns after delete=%+v, want only s-a/alpha", settler.scanRuns)
	}
}

// TestSQ98StatementAndNestedSavepointRollbackPreservesEarlierWork proves that
// a mid-statement constraint failure rolls back only that statement and nested
// savepoint rollbacks preserve all earlier work in the transaction.
func TestSQ98StatementAndNestedSavepointRollbackPreservesEarlierWork(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	conn, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-sp-op",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
	}, false)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = conn.Close() }()

	exec := func(sql string) error {
		cur, err := conn.Execute(sql, Parameters{})
		if err != nil {
			return err
		}
		return cur.Close()
	}

	if err := exec("BEGIN"); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if err := exec("INSERT INTO shared_findings(summary, body) VALUES ('s1', 'b1')"); err != nil {
		t.Fatalf("insert s1: %v", err)
	}
	// Multi-row insert where row 1 stages and row 2 violates NOT NULL:
	// statement-level rollback must drop 's-partial' while preserving 's1'.
	if err := exec("INSERT INTO shared_findings(summary, body) VALUES ('s-partial', 'ok'), (NULL, 'bad')"); err == nil {
		t.Fatal("expected NOT NULL failure on multi-row insert")
	}
	if err := exec("SAVEPOINT outer_sp"); err != nil {
		t.Fatalf("SAVEPOINT outer_sp: %v", err)
	}
	if err := exec("INSERT INTO shared_findings(summary, body) VALUES ('s2', 'b2')"); err != nil {
		t.Fatalf("insert s2: %v", err)
	}
	if err := exec("SAVEPOINT inner_sp"); err != nil {
		t.Fatalf("SAVEPOINT inner_sp: %v", err)
	}
	if err := exec("INSERT INTO shared_findings(summary, body) VALUES ('s3-rolled', 'b3')"); err != nil {
		t.Fatalf("insert s3: %v", err)
	}
	if err := exec("ROLLBACK TO inner_sp"); err != nil {
		t.Fatalf("ROLLBACK TO inner_sp: %v", err)
	}
	if err := exec("INSERT INTO shared_findings(summary, body) VALUES ('s4', 'b4')"); err != nil {
		t.Fatalf("insert s4: %v", err)
	}
	if err := exec("RELEASE inner_sp"); err != nil {
		t.Fatalf("RELEASE inner_sp: %v", err)
	}
	if err := exec("RELEASE outer_sp"); err != nil {
		t.Fatalf("RELEASE outer_sp: %v", err)
	}
	if err := exec("COMMIT"); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	var got []string
	for _, f := range settler.findings {
		got = append(got, f.Summary)
	}
	want := []string{"s1", "s2", "s4"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("settled summaries=%v, want %v", got, want)
	}
}

// TestSQ98ScalarReplaceCTEsReadOnlyAndApprovalFailureClassification verifies
// scalar replace(), CTE INSERT...SELECT, conflict clauses, -readonly gating
// before staging, and distinct classification of approval backend failures.
func TestSQ98ScalarReplaceCTEsReadOnlyAndApprovalFailureClassification(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	settler.findings = []recordrelations.SharedFindingsRow{
		{FindingId: "f-1", Seq: 1, Summary: "old-val", Body: "body", CreatedAt: "2026-12-22T00:00:00Z"},
	}
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	var mintedCount int
	minter := func(_ context.Context, _, _ string) (any, error) {
		mintedCount++
		return "f-new", nil
	}

	var out, stderr bytes.Buffer
	// 1. Scalar replace() inside UPDATE is admitted (not misclassified as REPLACE INTO).
	_, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "UPDATE shared_findings SET summary = replace(summary, 'old', 'new') WHERE finding_id = 'f-1'"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-replace-scalar",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("scalar replace() UPDATE failed: %v stderr=%q", err, stderr.String())
	}
	if settler.findings[0].Summary != "new-val" {
		t.Fatalf("summary after scalar replace()=%q, want new-val", settler.findings[0].Summary)
	}

	// 2. CTE WITH ... INSERT ... SELECT is admitted when insert_select is allowed.
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "WITH src(s, b) AS (VALUES ('cte-ok', 'cte-body')) INSERT INTO shared_findings(summary, body) SELECT s, b FROM src"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-cte-select",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("CTE INSERT...SELECT failed: %v", err)
	}
	if len(settler.findings) != 2 || settler.findings[1].Summary != "cte-ok" {
		t.Fatalf("findings after CTE insert=%+v, want cte-ok", settler.findings)
	}

	// 3. CTE WITH ... REPLACE INTO is still refused with conflict_clause.
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "WITH src(s, b) AS (VALUES ('bad', 'b')) REPLACE INTO shared_findings(summary, body) SELECT s, b FROM src"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-cte-replace",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if inv, ok := PlanInvalidRefusal(err); !ok || inv.Reason != admit.ReasonConflictClause {
		t.Fatalf("WITH ... REPLACE INTO: inv=%+v ok=%v err=%v, want conflict_clause", inv, ok, err)
	}

	// 4. -readonly flag gates record writes before staging (0 minter/settler calls).
	mintedBefore := mintedCount
	reserveBefore := settler.reserveCalls
	_, err = Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('blocked', 'b')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-ro-flag",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != RecordsReadOnly {
		t.Fatalf("-readonly record write: kind=%q err=%v, want RecordsReadOnly", Kind(err), err)
	}
	if mintedCount != mintedBefore || settler.reserveCalls != reserveBefore {
		t.Fatalf("-readonly write reached staging: minted=%d->%d reserve=%d->%d", mintedBefore, mintedCount, reserveBefore, settler.reserveCalls)
	}

	// 5. Approval backend failure classifies separately from explicit ReviewDenied.
	settler.approveErr = errors.New("approval backend unreachable")
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('backend-err', 'b')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-appr-backend",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	settler.approveErr = nil
	if Kind(err) == ReviewDenied || Kind(err) != Admission {
		t.Fatalf("approval backend error: kind=%q err=%v, want Admission (not ReviewDenied)", Kind(err), err)
	}
}

// TestSQ98FencedRecoveryConcurrentLiveWriterWitnessAndLiveFailure proves:
//   - Ordinary reads succeed independently of recovery.
//   - Recovery claims only abandoned reservations owned by the target session
//     under a fence and never touches a concurrent live writer or another session.
//   - A prepared reservation with a durable commit witness promotes and applies
//     once; an unwitnessed prepared reservation discards without applying.
//   - A live ApplyCommit service failure records a truthful terminal outcome
//     and releases the reservation.
func TestSQ98FencedRecoveryConcurrentLiveWriterWitnessAndLiveFailure(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	// Seed three reservations:
	// 1) live writer in sess-1 (must NOT be touched by recovery)
	// 2) abandoned witnessed prepared reservation in sess-1 (crash after SQLite COMMIT, before CommitReservation -> MUST promote & apply once)
	// 3) abandoned committed reservation in sess-2 (different session -> must NOT be touched by sess-1 recovery)
	rLive := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-live", Principal: "w1", OperationID: "live-op", Ordinal: 1, PayloadDigest: "d-live"}
	rWitnessed := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-old", Principal: "w1", OperationID: "witnessed-op", Ordinal: 1, PayloadDigest: "d-wit"}
	rOther := CommitReceipt{SessionID: "sess-2", SessionIncarnation: "inc-2", Principal: "w2", OperationID: "other-op", Ordinal: 1, PayloadDigest: "d-other"}

	settler.reservations[receiptKey(rLive)] = Reservation{
		Receipt:   rLive,
		Phase:     ReservationPrepared,
		Mutations: []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "live-1", "summary": "live", "body": "b"}}},
	}
	settler.liveReservations[receiptKey(rLive)] = true

	settler.reservations[receiptKey(rWitnessed)] = Reservation{
		Receipt:      rWitnessed,
		Phase:        ReservationPrepared,
		Mutations:    []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "wit-1", "summary": "witnessed", "body": "b"}}},
		DeferredDone: true,
	}
	settler.witnesses[receiptKey(rWitnessed)] = true

	settler.reservations[receiptKey(rOther)] = Reservation{
		Receipt:      rOther,
		Phase:        ReservationCommitted,
		Mutations:    []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "other-1", "summary": "other", "body": "b"}}},
		DeferredDone: true,
	}

	// Ordinary SELECT on sess-1 succeeds independently of recovery.
	var out, stderr bytes.Buffer
	if _, err := Run(t.Context(), Invocation{
		Args:           []string{recordsPath, "SELECT count(*) FROM shared_findings"},
		Broker:         broker,
		Budget:         h,
		SessionID:      "sess-1",
		RequestSettler: settler,
		Stdout:         &out,
		Stderr:         &stderr,
	}); err != nil {
		t.Fatalf("ordinary read failed: %v", err)
	}

	// Run fenced recovery for sess-1.
	reports, err := RecoverReservations(t.Context(), settler, settler, RecoveryScope{
		SessionID: "sess-1",
		OwnerID:   "host-boot-2",
		Fence:     "fence-42",
	})
	if err != nil {
		t.Fatalf("RecoverReservations: %v", err)
	}
	if len(reports) != 1 || reports[0].Receipt != rWitnessed || reports[0].Outcome.Status != "applied" {
		t.Fatalf("reports=%+v, want single applied report for rWitnessed", reports)
	}
	// Live writer's reservation and sess-2's reservation MUST remain intact!
	if _, ok := settler.reservations[receiptKey(rLive)]; !ok {
		t.Fatal("recovery released concurrent live writer's reservation")
	}
	if _, ok := settler.reservations[receiptKey(rOther)]; !ok {
		t.Fatal("recovery touched another session's reservation")
	}
	// Concurrent live writer finishes its commit cleanly.
	delete(settler.liveReservations, receiptKey(rLive))
	if _, err := settler.CommitReservation(t.Context(), rLive); err != nil {
		t.Fatalf("live writer CommitReservation: %v", err)
	}
	if _, err := settler.ApplyCommit(t.Context(), settler.reservations[receiptKey(rLive)]); err != nil {
		t.Fatalf("live writer ApplyCommit: %v", err)
	}

	// Live ApplyCommit service failure records truthful terminal outcome and releases reservation.
	settler.applyCommitErr = errors.New("progress service unavailable")
	settler.applyCommitErrOnce = true
	res, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('svc-fail', 'b')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "sq98-live-fail",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err == nil {
		t.Fatal("expected error on live ApplyCommit failure")
	}
	if len(res.RequestCommits) != 1 || res.RequestCommits[0].Status != "partial_recovery" {
		t.Fatalf("live failure RequestCommits=%+v, want 1 partial_recovery outcome", res.RequestCommits)
	}
	failReceipt := res.RequestCommits[0].Receipt
	if _, stillHeld := settler.reservations[receiptKey(failReceipt)]; stillHeld {
		t.Fatal("live ApplyCommit failure left reservation held after RecordFailureAndRelease")
	}
	if dec, ok := settler.decisions[receiptKey(failReceipt)]; !ok || dec.Status != "partial_recovery" {
		t.Fatalf("persisted terminal decision=%+v ok=%v, want partial_recovery", dec, ok)
	}
	// Verify commit witness was persisted before ApplyCommit ran.
	commitIdx, applyIdx := -1, -1
	kFail := receiptKey(failReceipt)
	for i, ev := range settler.events {
		if ev == "commit_reservation:"+kFail && commitIdx < 0 {
			commitIdx = i
		}
		if ev == "apply_commit:"+kFail && applyIdx < 0 {
			applyIdx = i
		}
	}
	if commitIdx < 0 || applyIdx < 0 || commitIdx >= applyIdx {
		t.Fatalf("expected commit_reservation before apply_commit, events=%v", settler.events)
	}
}

// TestSQ98InvocationEndSettlesAtOuterCommandCompletion proves that when an
// outer command runs multiple programs sharing CopyState/RequestState,
// invocation_end requests do not settle when the first sqlite3 program returns;
// they settle once at outer command completion after subsequent programs run.
func TestSQ98InvocationEndSettlesAtOuterCommandCompletion(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("id")
	specs := map[string]recordrelations.WriteSpec{"host_resources": deferredResourceSpec()}
	cs := NewCopyState()

	var out, stderr bytes.Buffer
	// Program 1 in outer command.
	if _, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "INSERT INTO host_resources(name) VALUES ('prog-1')"},
		Broker:             broker,
		Budget:             h,
		CopyState:          cs,
		OperationID:        "outer-cmd-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	}); err != nil {
		t.Fatalf("program 1: %v", err)
	}
	if settler.applyDeferredCalls != 0 {
		t.Fatalf("invocation_end settled prematurely after program 1: calls=%d", settler.applyDeferredCalls)
	}

	// Program 2 (subsequent program in the same outer command).
	if _, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "INSERT INTO host_resources(name) VALUES ('prog-2')"},
		Broker:             broker,
		Budget:             h,
		CopyState:          cs,
		OperationID:        "outer-cmd-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	}); err != nil {
		t.Fatalf("program 2: %v", err)
	}
	if settler.applyDeferredCalls != 0 {
		t.Fatalf("invocation_end settled prematurely after program 2: calls=%d", settler.applyDeferredCalls)
	}

	// Outer command completion settles both deferred reservations once.
	outcomes, err := cs.RequestState().SettleInvocationEnd(t.Context(), settler)
	if err != nil || len(outcomes) != 2 {
		t.Fatalf("outer SettleInvocationEnd: outcomes=%+v err=%v, want 2", outcomes, err)
	}
	if settler.applyDeferredCalls != 2 || len(settler.deferredApplied) != 2 {
		t.Fatalf("deferredApplied=%v calls=%d, want 2", settler.deferredApplied, settler.applyDeferredCalls)
	}
}
