package shell

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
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

// TestCommitBoundaryCleanRootPreAndPostCommitFailures proves that on a clean
// root (no dirty SQLite root pages):
//  1. A failure at COMMIT or outer RELEASE never marks the reservation
//     committed, releases it, surfaces any release error, and produces zero
//     service effects even after recovery.
//  2. A post-COMMIT promotion failure (ambiguous acknowledgement) never
//     releases the prepared reservation; recovery settles it once and repeated
//     recovery applies nothing twice.
func TestCommitBoundaryCleanRootPreAndPostCommitFailures(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	// 1a. Deferred FK violation at COMMIT on a clean root.
	fkCommitSQL := "CREATE TEMP TABLE p(id INTEGER PRIMARY KEY); " +
		"CREATE TEMP TABLE c(pid INTEGER REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED); " +
		"BEGIN; INSERT INTO c VALUES (999); INSERT INTO shared_findings(summary, body) VALUES ('never-commit', 'b'); COMMIT"
	_, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, fkCommitSQL},
		Broker:             broker,
		Budget:             h,
		OperationID:        "clean-fk-commit",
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
		t.Fatal("expected FK failure on COMMIT")
	}
	if settler.commitResCalls != 0 || settler.applyCommitCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("failed COMMIT produced effects: commitRes=%d apply=%d findings=%d", settler.commitResCalls, settler.applyCommitCalls, len(settler.findings))
	}
	if settler.releaseCalls != 1 || len(settler.reservations) != 0 {
		t.Fatalf("failed COMMIT did not release prepared reservation: releaseCalls=%d remaining=%d", settler.releaseCalls, len(settler.reservations))
	}

	// 1b. Deferred FK violation at outer SAVEPOINT RELEASE + release error must be surfaced.
	relErr := errors.New("reservation store unavailable on abort")
	settler.releaseErr = relErr
	settler.releaseErrOnce = true
	fkReleaseSQL := "CREATE TEMP TABLE p(id INTEGER PRIMARY KEY); " +
		"CREATE TEMP TABLE c(pid INTEGER REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED); " +
		"SAVEPOINT sp; INSERT INTO c VALUES (999); INSERT INTO shared_findings(summary, body) VALUES ('never-release', 'b'); RELEASE sp"
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, fkReleaseSQL},
		Broker:             broker,
		Budget:             h,
		OperationID:        "clean-fk-release",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err == nil || !errors.Is(err, relErr) {
		t.Fatalf("outer RELEASE failure did not surface release error: err=%v, want %v", err, relErr)
	}
	if settler.commitResCalls != 0 || settler.applyCommitCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("failed outer RELEASE produced effects: commitRes=%d apply=%d findings=%d", settler.commitResCalls, settler.applyCommitCalls, len(settler.findings))
	}
	// Recovery discards the remaining unwitnessed prepared reservation with zero effects.
	reports, recErr := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-2", Fence: "f-1"})
	if recErr != nil || len(reports) != 1 || !reports[0].Discarded || len(settler.findings) != 0 {
		t.Fatalf("recovery after failed RELEASE: reports=%+v err=%v findings=%d", reports, recErr, len(settler.findings))
	}

	// 2. Records-only CommitReservation outcomes on both COMMIT and outer SAVEPOINT RELEASE:
	// 2a. Confirmed pre-commit abort (ErrReservationNotCommitted) releases the prepared
	// reservation immediately with zero effects.
	for _, tc := range []struct {
		name string
		opID string
		sql  string
	}{
		{"commit", "clean-confirmed-abort-commit", "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('aborted-commit', 'b'); COMMIT"},
		{"release", "clean-confirmed-abort-release", "SAVEPOINT sp; INSERT INTO shared_findings(summary, body) VALUES ('aborted-release', 'b'); RELEASE sp"},
	} {
		relBefore := settler.releaseCalls
		settler.commitResErr = fmt.Errorf("%w: store rejected", ErrReservationNotCommitted)
		settler.commitResErrOnce = true
		settler.commitResPersistBeforeErr = false
		_, err = Run(t.Context(), Invocation{
			Args:               []string{recordsPath, tc.sql},
			Broker:             broker,
			Budget:             h,
			OperationID:        tc.opID,
			SessionID:          "sess-1",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
			IDMinter:           minter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		})
		if err == nil || !errors.Is(err, ErrReservationNotCommitted) {
			t.Fatalf("confirmed abort (%s): err=%v, want ErrReservationNotCommitted", tc.name, err)
		}
		if settler.releaseCalls != relBefore+1 || len(settler.reservations) != 0 || len(settler.findings) != 0 {
			t.Fatalf("confirmed abort (%s): releaseCalls=%d reservations=%d findings=%d", tc.name, settler.releaseCalls, len(settler.reservations), len(settler.findings))
		}
	}
}

// TestCommitBoundaryCleanRootAmbiguousCommitOutcomes proves both
// no-persistence and persist-before-error CommitReservation outcomes on both
// COMMIT and outer SAVEPOINT RELEASE for a clean (records-only) root.
func TestCommitBoundaryCleanRootAmbiguousCommitOutcomes(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	// 1. Ambiguous CommitReservation with NO persistence (crash before durable transition)
	// on both COMMIT and outer SAVEPOINT RELEASE: returns Uncertain, never reports committed,
	// never releases on unknown outcome; recovery discards the unwitnessed prepared row with
	// zero effects, and an idempotent retry with the same OperationID commits once.
	for _, tc := range []struct {
		name    string
		opID    string
		summary string
		sql     string
	}{
		{"commit", "clean-nopersist-commit", "nopersist-commit", "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('nopersist-commit', 'b'); COMMIT"},
		{"release", "clean-nopersist-release", "nopersist-release", "SAVEPOINT sp; INSERT INTO shared_findings(summary, body) VALUES ('nopersist-release', 'b'); RELEASE sp"},
	} {
		relBefore := settler.releaseCalls
		findingsBefore := len(settler.findings)
		settler.commitResErr = errors.New("connection reset before persistence")
		settler.commitResErrOnce = true
		settler.commitResPersistBeforeErr = false
		_, err := Run(t.Context(), Invocation{
			Args:               []string{recordsPath, tc.sql},
			Broker:             broker,
			Budget:             h,
			OperationID:        tc.opID,
			SessionID:          "sess-1",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
			IDMinter:           minter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		})
		if Kind(err) != Uncertain {
			t.Fatalf("no-persistence (%s): kind=%q err=%v, want Uncertain", tc.name, Kind(err), err)
		}
		if settler.releaseCalls != relBefore {
			t.Fatalf("no-persistence (%s): abort must not release on unknown outcome: releaseCalls=%d, want %d", tc.name, settler.releaseCalls, relBefore)
		}
		if len(settler.findings) != findingsBefore {
			t.Fatalf("no-persistence (%s): produced effects before commit: %+v", tc.name, settler.findings)
		}
		reports, recErr := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-np-" + tc.name, Fence: "f-np-" + tc.name})
		if recErr != nil || len(reports) != 1 || !reports[0].Discarded || len(settler.findings) != findingsBefore {
			t.Fatalf("no-persistence (%s) recovery: reports=%+v err=%v findings=%d", tc.name, reports, recErr, len(settler.findings))
		}
		_, err = Run(t.Context(), Invocation{
			Args:               []string{recordsPath, tc.sql},
			Broker:             broker,
			Budget:             h,
			OperationID:        tc.opID,
			SessionID:          "sess-1",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
			IDMinter:           minter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		})
		if err != nil {
			t.Fatalf("no-persistence (%s) retry failed: %v", tc.name, err)
		}
		if len(settler.findings) != findingsBefore+1 || settler.findings[findingsBefore].Summary != tc.summary {
			t.Fatalf("no-persistence (%s) retry findings=%+v, want +%s", tc.name, settler.findings, tc.summary)
		}
	}

	// 2. Ambiguous CommitReservation WITH persist-before-error on both COMMIT and outer
	// SAVEPOINT RELEASE: live reconciliation by stable receipt when LookupDecision
	// succeeds, and Uncertain + single recovery when LookupDecision also fails.
	for _, tc := range []struct {
		name      string
		opID      string
		summary   string
		sql       string
		lookupErr error
	}{
		{"commit-reconcile", "clean-persist-commit-live", "persist-commit-live", "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('persist-commit-live', 'b'); COMMIT", nil},
		{"release-reconcile", "clean-persist-release-live", "persist-release-live", "SAVEPOINT sp; INSERT INTO shared_findings(summary, body) VALUES ('persist-release-live', 'b'); RELEASE sp", nil},
		{"commit-recover", "clean-persist-commit-rec", "persist-commit-rec", "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('persist-commit-rec', 'b'); COMMIT", errors.New("lookup unavailable")},
		{"release-recover", "clean-persist-release-rec", "persist-release-rec", "SAVEPOINT sp; INSERT INTO shared_findings(summary, body) VALUES ('persist-release-rec', 'b'); RELEASE sp", errors.New("lookup unavailable")},
	} {
		relBefore := settler.releaseCalls
		findingsBefore := len(settler.findings)
		applyBefore := settler.applyCommitCalls
		settler.commitResErr = errors.New("ambiguous commit ack")
		settler.commitResErrOnce = true
		settler.commitResPersistBeforeErr = true
		settler.lookupErr = tc.lookupErr
		settler.lookupErrOnce = tc.lookupErr != nil
		if tc.lookupErr != nil {
			settler.lookupErrSkip = 1
		} else {
			settler.lookupErrSkip = 0
		}
		_, err := Run(t.Context(), Invocation{
			Args:               []string{recordsPath, tc.sql},
			Broker:             broker,
			Budget:             h,
			OperationID:        tc.opID,
			SessionID:          "sess-1",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
			IDMinter:           minter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		})
		if settler.releaseCalls != relBefore {
			t.Fatalf("persist-before-error (%s): abort released reservation: releaseCalls=%d, want %d", tc.name, settler.releaseCalls, relBefore)
		}
		if tc.lookupErr == nil {
			if err != nil {
				t.Fatalf("persist-before-error (%s) live reconciliation failed: %v", tc.name, err)
			}
			if len(settler.findings) != findingsBefore+1 || settler.applyCommitCalls != applyBefore+1 {
				t.Fatalf("persist-before-error (%s) live reconciliation: findings=%d apply=%d", tc.name, len(settler.findings), settler.applyCommitCalls)
			}
		} else {
			if Kind(err) != Uncertain {
				t.Fatalf("persist-before-error (%s): kind=%q err=%v, want Uncertain", tc.name, Kind(err), err)
			}
			if len(settler.findings) != findingsBefore {
				t.Fatalf("persist-before-error (%s): applied before recovery: %+v", tc.name, settler.findings)
			}
			reports, recErr := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-" + tc.name, Fence: "f-" + tc.name})
			if recErr != nil || len(reports) != 1 || reports[0].Outcome.Status != "applied" {
				t.Fatalf("persist-before-error (%s) recovery: reports=%+v err=%v", tc.name, reports, recErr)
			}
			if len(settler.findings) != findingsBefore+1 || settler.findings[findingsBefore].Summary != tc.summary || settler.applyCommitCalls != applyBefore+1 {
				t.Fatalf("persist-before-error (%s) after recovery: findings=%+v apply=%d", tc.name, settler.findings, settler.applyCommitCalls)
			}
		}
		reports2, recErr2 := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-repeat-" + tc.name, Fence: "f-repeat-" + tc.name})
		if recErr2 != nil || len(reports2) != 0 || settler.applyCommitCalls != applyBefore+1 {
			t.Fatalf("persist-before-error (%s) repeated recovery duplicated work: reports=%+v err=%v apply=%d", tc.name, reports2, recErr2, settler.applyCommitCalls)
		}
	}
}

// TestCommitBoundaryDirtyRootPreCommitAndPostCommitPromotionFailure proves:
//  1. Pre-commit publish failure releases the prepared reservation (surfacing
//     release errors) and leaves zero root or service effects.
//  2. Post-commit CommitReservation failure does NOT release the prepared
//     reservation; root state and outbox witness survive; restart/reopen
//     promotes and settles the service effect once (even if the reservation
//     row was lost and reconstructed solely from the outbox witness), and
//     repeated recovery applies nothing twice.
func TestCommitBoundaryDirtyRootPreCommitAndPostCommitPromotionFailure(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	// Initialize mainPath before injecting the pre-commit publish failure so
	// bootstrap succeeds and the failure hits the mixed root+records COMMIT.
	if _, err := Run(t.Context(), Invocation{
		Args:        []string{mainPath, "SELECT 1"},
		Broker:      broker,
		Budget:      h,
		OperationID: "dirty-init",
		AdmitWrite:  func(context.Context, Write) error { return nil },
		Stdout:      &out,
		Stderr:      &stderr,
	}); err != nil {
		t.Fatalf("init mainPath: %v", err)
	}

	// 1. Pre-commit failure on dirty root + release error surfaced.
	pubErr := errors.New("publish aborted before commit")
	relErr := errors.New("release failed after pre-commit abort")
	broker.failPublish = pubErr
	settler.releaseErr = relErr
	settler.releaseErrOnce = true
	_, err := Run(t.Context(), Invocation{
		Args:               []string{mainPath, "ATTACH '" + recordsPath + "' AS records; BEGIN; CREATE TABLE main.t_aborted(x INT); INSERT INTO records.shared_findings(summary, body) VALUES ('aborted', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-pre-abort",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		AdmitWrite:         func(context.Context, Write) error { return nil },
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	broker.failPublish = nil
	if err == nil || !errors.Is(err, pubErr) || !errors.Is(err, relErr) {
		t.Fatalf("dirty pre-commit abort must surface both publish and release errors: err=%v", err)
	}
	if settler.applyCommitCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("aborted dirty tx produced service effects: %+v", settler.findings)
	}
	// Clean up the unwitnessed reservation via recovery.
	_, _ = RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-1", Fence: "f-0"})
}

// TestCommitBoundaryDirtyRootPostCommitPromotionAndWitnessRestore proves that
// post-commit CommitReservation failure does not release the reservation,
// non-ErrReservationNotFound errors and mismatched principals retain the
// outbox witness without restoring, and typed ErrReservationNotFound with
// matching scope/principal restores and settles once.
func TestCommitBoundaryDirtyRootPostCommitPromotionAndWitnessRestore(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	// SQLite commits main.t_committed + complete outbox witness, then CommitReservation fails.
	releaseBefore := settler.releaseCalls
	settler.commitResErr = errors.New("promotion store temporarily unavailable")
	settler.commitResErrOnce = true
	_, err := Run(t.Context(), Invocation{
		Args:               []string{mainPath, "ATTACH '" + recordsPath + "' AS records; BEGIN; CREATE TABLE main.t_committed(x INT); INSERT INTO records.shared_findings(summary, body) VALUES ('dirty-post-fail', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-post-fail",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		AdmitWrite:         func(context.Context, Write) error { return nil },
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != Uncertain {
		t.Fatalf("post-commit promotion failure: kind=%q err=%v, want Uncertain", Kind(err), err)
	}
	if settler.releaseCalls != releaseBefore {
		t.Fatalf("abort called ReleaseReservation on post-commit error: releaseCalls=%d, want %d", settler.releaseCalls, releaseBefore)
	}
	if len(settler.reservations) != 1 || len(settler.findings) != 0 {
		t.Fatalf("after post-commit failure: reservations=%d findings=%d, want 1 and 0", len(settler.reservations), len(settler.findings))
	}

	// 2b. Simulate restart where the prepared reservation row was lost, and verify:
	// - Non-ErrReservationNotFound promotion error (e.g., ownership conflict) NEVER
	//   calls RestoreCommittedWitness and RETAINS the witness in main.howl_outbox.
	// - Scope/principal mismatch NEVER restores and RETAINS the witness.
	// - Typed ErrReservationNotFound with matching scope/principal restores and settles once.
	clear(settler.reservations)
	out.Reset()
	stderr.Reset()
	settler.commitResErr = errors.New("ownership conflict on reservation")
	settler.commitResErrOnce = true
	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "SELECT count(*) FROM main.t_committed"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-reopen-conflict",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		RequestSettler:     settler,
		Recovery: &RecoveryConfig{
			Store: settler,
			Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-2a", Fence: "f-2a"},
		},
		Stdout: &out,
		Stderr: &stderr,
	})
	if err == nil {
		t.Fatal("expected reopen during ownership conflict to return error and retain witness")
	}
	if settler.restoreWitnessCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("non-ErrReservationNotFound error must not restore witness: restoreCalls=%d findings=%+v", settler.restoreWitnessCalls, settler.findings)
	}

	// Mismatched principal must reject recovery and retain the witness.
	out.Reset()
	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "SELECT count(*) FROM main.t_committed"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-reopen-wrong-principal",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "other-worker",
		RequestSettler:     settler,
		Recovery: &RecoveryConfig{
			Store: settler,
			Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-2b", Fence: "f-2b"},
		},
		Stdout: &out,
		Stderr: &stderr,
	})
	if err == nil {
		t.Fatal("expected reopen with mismatched principal to return error and retain witness")
	}
	if settler.restoreWitnessCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("mismatched principal must not restore witness: restoreCalls=%d findings=%+v", settler.restoreWitnessCalls, settler.findings)
	}

	// Matching session + incarnation + principal with typed ErrReservationNotFound restores and settles once.
	out.Reset()
	stderr.Reset()
	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "SELECT count(*) FROM main.t_committed"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-reopen-recover",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		RequestSettler:     settler,
		Recovery: &RecoveryConfig{
			Store: settler,
			Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-2", Fence: "f-2"},
		},
		Stdout: &out,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("reopen recovery failed: %v stderr=%q", err, stderr.String())
	}
	if strings.TrimSpace(out.String()) != "0" {
		t.Fatalf("root table main.t_committed not present after restart: stdout=%q", out.String())
	}
	if settler.restoreWitnessCalls != 1 || len(settler.findings) != 1 || settler.findings[0].Summary != "dirty-post-fail" || settler.applyCommitCalls != 1 {
		t.Fatalf("witness recovery did not settle exactly once: restoreCalls=%d findings=%+v applyCalls=%d", settler.restoreWitnessCalls, settler.findings, settler.applyCommitCalls)
	}
	// Repeated recovery applies nothing twice.
	reports, recErr := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-3", Fence: "f-3"})
	if recErr != nil || len(reports) != 0 || settler.applyCommitCalls != 1 {
		t.Fatalf("repeated recovery duplicated work: reports=%+v err=%v applyCalls=%d", reports, recErr, settler.applyCommitCalls)
	}
}

// TestCommitBoundaryDirtyRootPostCommitPublisherError proves that when SQLite
// COMMIT succeeds inside publish's callback (recording markSQLiteCommitted) and
// publish then returns an error, abort never releases the reservation and
// reopen recovers and settles the request exactly once.
func TestCommitBoundaryDirtyRootPostCommitPublisherError(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	if _, err := Run(t.Context(), Invocation{
		Args:        []string{mainPath, "SELECT 1"},
		Broker:      broker,
		Budget:      h,
		OperationID: "dirty-pub-init",
		AdmitWrite:  func(context.Context, Write) error { return nil },
		Stdout:      &out,
		Stderr:      &stderr,
	}); err != nil {
		t.Fatalf("init mainPath: %v", err)
	}

	releaseBefore := settler.releaseCalls
	broker.failPublishAfterCommit = errors.New("publisher error after sqlite commit")
	_, err := Run(t.Context(), Invocation{
		Args:               []string{mainPath, "ATTACH '" + recordsPath + "' AS records; BEGIN; CREATE TABLE main.t_pub_err(x INT); INSERT INTO records.shared_findings(summary, body) VALUES ('dirty-pub-err', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-pub-err",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		AdmitWrite:         func(context.Context, Write) error { return nil },
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err == nil {
		t.Fatal("expected publisher error after SQLite commit")
	}
	if settler.releaseCalls != releaseBefore {
		t.Fatalf("post-commit publisher error triggered ReleaseReservation: releaseCalls=%d, want %d", settler.releaseCalls, releaseBefore)
	}
	if len(settler.findings) != 0 {
		t.Fatalf("post-commit publisher error applied prematurely: %+v", settler.findings)
	}
	out.Reset()
	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "SELECT count(*) FROM main.t_pub_err"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-pub-err-recover",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		RequestSettler:     settler,
		Recovery: &RecoveryConfig{
			Store: settler,
			Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-4", Fence: "f-4"},
		},
		Stdout: &out,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("reopen after post-commit publisher error failed: %v", err)
	}
	if len(settler.findings) != 1 || settler.findings[0].Summary != "dirty-pub-err" || settler.applyCommitCalls != 1 {
		t.Fatalf("recovery after post-commit publisher error: findings=%+v applyCalls=%d", settler.findings, settler.applyCommitCalls)
	}
}

// TestCommitBoundaryConflictingPromotionReturnRejected proves that a
// CommitReservation success returning a conflicting typed receipt identity is
// rejected (never relabeled or applied) across clean commit, dirty commit, and
// fenced recovery, and retains any outbox witness without effects.
func TestCommitBoundaryConflictingPromotionReturnRejected(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	// 1. Clean-root CommitReservation returning a conflicting OperationID.
	conflictReceipt := CommitReceipt{
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		OperationID:        "different-op",
		Ordinal:            1,
		PayloadDigest:      "mismatch",
	}
	relBefore := settler.releaseCalls
	settler.commitResOverrideReceipt = &conflictReceipt
	settler.commitResOverrideOnce = true
	_, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('conflict-clean', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "clean-conflict-return",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("clean conflicting return: err=%v, want ErrOperationConflict", err)
	}
	if settler.releaseCalls != relBefore || settler.applyCommitCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("clean conflicting return must not release or apply: release=%d apply=%d findings=%d", settler.releaseCalls, settler.applyCommitCalls, len(settler.findings))
	}

	// 2. RecoverReservations with a witnessed prepared reservation whose CommitReservation
	// returns a conflicting receipt must reject without applying.
	for k := range settler.reservations {
		settler.witnesses[k] = true
		r := settler.reservations[k]
		r.Phase = ReservationPrepared
		settler.reservations[k] = r
		delete(settler.decisions, k)
	}
	settler.commitResOverrideReceipt = &conflictReceipt
	settler.commitResOverrideOnce = true
	reports, recErr := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-c1", Fence: "fc-1"})
	if !errors.Is(recErr, ErrOperationConflict) || len(reports) != 1 || !errors.Is(reports[0].Err, ErrOperationConflict) {
		t.Fatalf("recovery conflicting return: reports=%+v err=%v, want ErrOperationConflict", reports, recErr)
	}
	if settler.applyCommitCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("recovery conflicting return applied effects: apply=%d findings=%d", settler.applyCommitCalls, len(settler.findings))
	}
	clear(settler.reservations)
	clear(settler.witnesses)
	clear(settler.decisions)

	// 3. Dirty-root CommitReservation returning a conflicting receipt rejects without
	// applying and leaves the outbox witness intact for an authentic reopen.
	settler.commitResOverrideReceipt = &conflictReceipt
	settler.commitResOverrideOnce = true
	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "ATTACH '" + recordsPath + "' AS records; BEGIN; CREATE TABLE main.t_conflict(x INT); INSERT INTO records.shared_findings(summary, body) VALUES ('conflict-dirty', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-conflict-return",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		AdmitWrite:         func(context.Context, Write) error { return nil },
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("dirty conflicting return: err=%v, want ErrOperationConflict", err)
	}
	if settler.applyCommitCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("dirty conflicting return applied effects: apply=%d findings=%d", settler.applyCommitCalls, len(settler.findings))
	}
}

// TestCommitBoundaryWitnessScopeAndPayloadMismatchRetainsWitness proves that
// stale session incarnation, different binding, and tampered witness payload
// (even with a recomputed valid envelope hash) all retain the outbox witness
// without calling RestoreCommittedWitness or applying effects, while matching
// active scope recovers once and exact retry does not duplicate.
func TestCommitBoundaryWitnessScopeAndPayloadMismatchRetainsWitness(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	settler.commitResErr = errors.New("promotion store unavailable")
	settler.commitResErrOnce = true
	_, err := Run(t.Context(), Invocation{
		Args:               []string{mainPath, "ATTACH '" + recordsPath + "' AS records; BEGIN; CREATE TABLE main.t_scope(x INT); INSERT INTO records.shared_findings(summary, body) VALUES ('scoped-item', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-scope-op",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		Binding:            "bind-1",
		AdmitWrite:         func(context.Context, Write) error { return nil },
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != Uncertain {
		t.Fatalf("initial post-commit failure: kind=%q err=%v, want Uncertain", Kind(err), err)
	}
	clear(settler.reservations)

	// 1. Stale incarnation & different binding retain witness with zero effects.
	for _, tc := range []struct {
		name    string
		inc     string
		binding string
	}{
		{"stale-incarnation", "inc-2", "bind-1"},
		{"different-binding", "inc-1", "bind-2"},
	} {
		_, err = Run(t.Context(), Invocation{
			Args:               []string{mainPath, "SELECT count(*) FROM main.t_scope"},
			Broker:             broker,
			Budget:             h,
			OperationID:        "reopen-" + tc.name,
			SessionID:          "sess-1",
			SessionIncarnation: tc.inc,
			Principal:          "worker-1",
			Binding:            tc.binding,
			RequestSettler:     settler,
			Recovery:           &RecoveryConfig{Store: settler, Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-" + tc.name, Fence: "f-" + tc.name}},
			Stdout:             &out,
			Stderr:             &stderr,
		})
		if !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("%s: err=%v, want ErrOperationConflict", tc.name, err)
		}
		if settler.restoreWitnessCalls != 0 || len(settler.findings) != 0 {
			t.Fatalf("%s must not restore or apply: restoreCalls=%d findings=%+v", tc.name, settler.restoreWitnessCalls, settler.findings)
		}
	}

	// 2. Payload mismatch with validly recomputed envelope ID retains witness without effects.
	db, err := sql.Open("sqlite", filepath.Join(h.dir, h.roots[mainPath]+" space.db"))
	if err != nil {
		t.Fatalf("open main db: %v", err)
	}
	defer db.Close()
	var origID, origPayload string
	if err := db.QueryRowContext(t.Context(), "SELECT id, payload FROM howl_outbox WHERE id LIKE 'rcw:%'").Scan(&origID, &origPayload); err != nil {
		t.Fatalf("read original witness: %v", err)
	}
	tampered, err := decodeRecordCommitWitness(origID, origPayload)
	if err != nil {
		t.Fatalf("decode witness: %v", err)
	}
	tampered.Mutations[0].Values["summary"] = "tampered-item"
	tamperedID, tamperedPayload, err := encodeRecordCommitWitness(tampered)
	if err != nil {
		t.Fatalf("encode tampered witness: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), "UPDATE howl_outbox SET id=?, payload=? WHERE id=?", tamperedID, string(tamperedPayload), origID); err != nil {
		t.Fatalf("write tampered witness: %v", err)
	}
	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "SELECT count(*) FROM main.t_scope"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "reopen-tampered",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		Binding:            "bind-1",
		RequestSettler:     settler,
		Recovery:           &RecoveryConfig{Store: settler, Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-tamper", Fence: "f-tamper"}},
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("tampered payload: err=%v, want ErrOperationConflict", err)
	}
	if settler.restoreWitnessCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("tampered payload must not restore or apply: restoreCalls=%d findings=%+v", settler.restoreWitnessCalls, settler.findings)
	}
	var outboxCount int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM howl_outbox WHERE id=?", tamperedID).Scan(&outboxCount); err != nil || outboxCount != 1 {
		t.Fatalf("tampered witness was not retained in howl_outbox: count=%d err=%v", outboxCount, err)
	}

	// 3. Restore authentic witness; matching active scope settles once and exact retry replays cleanly.
	if _, err := db.ExecContext(t.Context(), "UPDATE howl_outbox SET id=?, payload=? WHERE id=?", origID, origPayload, tamperedID); err != nil {
		t.Fatalf("restore authentic witness: %v", err)
	}
	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "SELECT count(*) FROM main.t_scope"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "reopen-authentic",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		Binding:            "bind-1",
		RequestSettler:     settler,
		Recovery:           &RecoveryConfig{Store: settler, Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-ok", Fence: "f-ok"}},
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("authentic reopen failed: %v", err)
	}
	if settler.restoreWitnessCalls != 1 || len(settler.findings) != 1 || settler.findings[0].Summary != "scoped-item" || settler.applyCommitCalls != 1 {
		t.Fatalf("authentic recovery: restoreCalls=%d findings=%+v applyCalls=%d", settler.restoreWitnessCalls, settler.findings, settler.applyCommitCalls)
	}
	// Exact retry with original OperationID + scope replays without duplicating.
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('scoped-item', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "dirty-scope-op",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		Binding:            "bind-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil || settler.applyCommitCalls != 1 || len(settler.findings) != 1 {
		t.Fatalf("exact retry duplicated work: err=%v applyCalls=%d findings=%+v", err, settler.applyCommitCalls, settler.findings)
	}
}

// TestCommitBoundaryReturnedMutationTamperingRejected proves that ReserveAndValidate
// and CommitReservation returns carrying a conflicting receipt, different op,
// changed value, or missing deferred subset are rejected without relabeling or
// applying, preserving pending evidence after a possibly durable transition.
func TestCommitBoundaryReturnedMutationTamperingRejected(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	specs := map[string]recordrelations.WriteSpec{
		"shared_findings": sharedFindingsSpec(),
		"host_resources":  deferredResourceSpec(),
	}
	runMixed := func(opID, summary string) error {
		_, err := Run(t.Context(), Invocation{
			Args: []string{recordsPath, fmt.Sprintf(
				"BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('%s', 'b'); INSERT INTO host_resources(name) VALUES ('def-%s'); COMMIT",
				summary, summary,
			)},
			Broker:             broker,
			Budget:             h,
			OperationID:        opID,
			SessionID:          "sess-1",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    specs,
			IDMinter:           minter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		})
		return err
	}

	// 1. ReserveAndValidate returning a conflicting receipt is rejected (never overwritten).
	settler.reserveMutateFn = func(r Reservation) Reservation {
		r.Receipt.OperationID = "hijacked-op"
		return r
	}
	if err := runMixed("tamper-reserve-receipt", "r1"); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("tampered ReserveAndValidate receipt: err=%v, want ErrOperationConflict", err)
	}
	if settler.commitResCalls != 0 || settler.applyCommitCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("tampered reserve proceeded: commitRes=%d apply=%d findings=%d", settler.commitResCalls, settler.applyCommitCalls, len(settler.findings))
	}
	clear(settler.reservations)

	// 2. CommitReservation returning a different op, changed value, or missing deferred subset.
	for _, tc := range []struct {
		name   string
		mutate func(Reservation) Reservation
	}{
		{"different-op", func(r Reservation) Reservation { r.Mutations[0].Op = StagedDelete; return r }},
		{"changed-value", func(r Reservation) Reservation { r.Mutations[0].Values["summary"] = "tampered"; return r }},
		{"missing-deferred", func(r Reservation) Reservation { r.Deferred = nil; return r }},
	} {
		relBefore := settler.releaseCalls
		settler.commitMutateFn = tc.mutate
		err := runMixed("tamper-commit-"+tc.name, tc.name)
		if !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("commit %s: err=%v, want ErrOperationConflict", tc.name, err)
		}
		if settler.releaseCalls != relBefore {
			t.Fatalf("commit %s released reservation after possibly durable transition: release=%d, want %d", tc.name, settler.releaseCalls, relBefore)
		}
		if settler.applyCommitCalls != 0 || len(settler.findings) != 0 || len(settler.deferredApplied) != 0 {
			t.Fatalf("commit %s applied effects: apply=%d findings=%d deferred=%d", tc.name, settler.applyCommitCalls, len(settler.findings), len(settler.deferredApplied))
		}
	}

	// 3. Recovery path uses the same owner: missing deferred subset on recovery promotion is rejected.
	for k, r := range settler.reservations {
		r.Phase = ReservationPrepared
		settler.reservations[k] = r
		settler.witnesses[k] = true
		delete(settler.decisions, k)
	}
	settler.commitMutateFn = func(r Reservation) Reservation { r.Deferred = nil; return r }
	reports, recErr := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-tamper", Fence: "ft-1"})
	if !errors.Is(recErr, ErrOperationConflict) || len(reports) == 0 {
		t.Fatalf("recovery missing deferred subset: reports=%+v err=%v, want ErrOperationConflict", reports, recErr)
	}
	if settler.applyCommitCalls != 0 || len(settler.findings) != 0 || len(settler.deferredApplied) != 0 {
		t.Fatalf("recovery missing deferred applied effects: apply=%d findings=%d deferred=%d", settler.applyCommitCalls, len(settler.findings), len(settler.deferredApplied))
	}
}

// TestIntentDigestTypedReferenceVsUnrelatedEqualScalar proves that replay and
// recovery normalize ONLY declared typed ReferenceColumns pointing to an
// earlier minted parent relation, while preserving unrelated literal scalars
// even when they equal a minted ID and sit in a column ending in "_id".
func TestIntentDigestTypedReferenceVsUnrelatedEqualScalar(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")
	var out, stderr bytes.Buffer

	scanSpec := recordrelations.WriteSpec{
		Relation:         recordrelations.ScanRuns,
		Forms:            []recordrelations.WriteForm{recordrelations.WriteFormInsert, recordrelations.WriteFormInsertSelect},
		HostColumns:      []string{"scan_id", "created_at", "started_at"},
		IDColumn:         "scan_id",
		ReferenceColumns: map[string]recordrelations.Name{"pass_id": recordrelations.SharedFindings},
		Defaults:         map[string]any{"scanner": "s", "coverage_state": "full", "fingerprint_scheme": "v1", "created_at": "2026-12-22T00:00:00Z", "started_at": "2026-12-22T00:00:00Z"},
		Settles:          recordrelations.SettleCommit,
		Effect:           recordrelations.EffectHostState,
	}
	specs := map[string]recordrelations.WriteSpec{
		"shared_findings": sharedFindingsSpec(),
		"scan_runs":       scanSpec,
	}

	// 1. Genuine typed reference (scan_runs.pass_id -> shared_findings): exact retry
	// mints a fresh parent ID (f-2 vs f-1) yet produces the same PayloadDigest and replays once.
	refSQL := "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('parent', 'b'); " +
		"INSERT INTO scan_runs(pass_id, state) SELECT finding_id, 'running' FROM shared_findings WHERE summary='parent'; COMMIT"
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := Run(t.Context(), Invocation{
			Args:               []string{recordsPath, refSQL},
			Broker:             broker,
			Budget:             h,
			OperationID:        "typed-ref-replay",
			SessionID:          "sess-1",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    specs,
			IDMinter:           minter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		}); err != nil {
			t.Fatalf("typed-ref attempt %d failed: %v", attempt, err)
		}
	}
	if settler.applyCommitCalls != 1 || len(settler.findings) != 1 {
		t.Fatalf("typed-ref exact retry did not deduplicate: applyCalls=%d findings=%d", settler.applyCommitCalls, len(settler.findings))
	}

	// Verify outbox witness round-trip and payload validation preserve the typed reference.
	settler.commitResErr = errors.New("unavailable")
	settler.commitResErrOnce = true
	_, err := Run(t.Context(), Invocation{
		Args: []string{mainPath, "ATTACH '" + recordsPath + "' AS records; BEGIN; CREATE TABLE main.t_ref(x INT); " +
			"INSERT INTO records.shared_findings(summary, body) VALUES ('parent-rec', 'b'); " +
			"INSERT INTO records.scan_runs(pass_id, state) SELECT finding_id, 'running' FROM records.shared_findings WHERE summary='parent-rec'; COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "typed-ref-recover",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		AdmitWrite:         func(context.Context, Write) error { return nil },
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != Uncertain {
		t.Fatalf("typed-ref dirty commit: kind=%q err=%v, want Uncertain", Kind(err), err)
	}
	clear(settler.reservations)
	if _, err := Run(t.Context(), Invocation{
		Args:               []string{mainPath, "SELECT count(*) FROM main.t_ref"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "typed-ref-reopen",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		RequestSettler:     settler,
		Recovery:           &RecoveryConfig{Store: settler, Scope: RecoveryScope{SessionID: "sess-1", OwnerID: "boot-ref", Fence: "f-ref"}},
		Stdout:             &out,
		Stderr:             &stderr,
	}); err != nil {
		t.Fatalf("typed-ref witness recovery failed: %v", err)
	}
	if settler.applyCommitCalls != 2 || len(settler.findings) != 2 {
		t.Fatalf("typed-ref witness recovery: applyCalls=%d findings=%d", settler.applyCommitCalls, len(settler.findings))
	}

	// 2. Unrelated equal scalar in a column ending in "_id" (scan_runs.root_id is NOT in
	// ReferenceColumns): literal value matching the minted ID is NOT normalized, so a second
	// run with a different literal in root_id produces a different PayloadDigest -> ErrOperationConflict.
	literalSQL := "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('lit-parent', 'b'); " +
		"INSERT INTO scan_runs(root_id, state) SELECT finding_id, 'running' FROM shared_findings WHERE summary='lit-parent'; COMMIT"
	if _, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, literalSQL},
		Broker:             broker,
		Budget:             h,
		OperationID:        "unrelated-equal-scalar",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	}); err != nil {
		t.Fatalf("unrelated-equal-scalar initial commit failed: %v", err)
	}
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, literalSQL},
		Broker:             broker,
		Budget:             h,
		OperationID:        "unrelated-equal-scalar",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("unrelated _id column with different minted scalar must NOT alias: err=%v, want ErrOperationConflict", err)
	}
}
