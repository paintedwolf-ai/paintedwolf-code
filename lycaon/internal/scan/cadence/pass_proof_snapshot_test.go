package cadence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type proofSnapshotHook struct {
	db.ReadHandle
	onBeginRead func(call int)
	calls       atomic.Int64
}

func (h *proofSnapshotHook) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := h.ReadHandle.BeginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	var dummy int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM sqlite_master LIMIT 1").Scan(&dummy); err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, err
	}
	if h.onBeginRead != nil {
		h.onBeginRead(int(h.calls.Add(1)))
	}
	return tx, nil
}

// TestRecordProofsForPassPathUsesOneSnapshot verifies that recordProofsForPassPath
// reads scans and path obligations from one snapshot so a concurrent scan bind
// clearing the obligation cannot publish a proof missing the new scan.
func TestRecordProofsForPassPathUsesOneSnapshot(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "cadence-proof-snap.db")
	hook := &proofSnapshotHook{ReadHandle: rawDB}
	sqlStore := scanbase.NewSQLStore(hook)
	const (
		rootPath  = "/repo/proof-snap"
		projectID = "proj-proof-snap"
		rootID    = "root-proof-snap"
		passID    = "pass-proof-snap"
	)
	t0 := time.Date(2026, 4, 2, 15, 0, 0, 0, time.UTC)

	makeScan := func(id, scanner string, at time.Time) api.CodeScan {
		return api.CodeScan{
			ID: id, AssessmentID: passID, CanonicalPath: rootPath,
			SourceSnapshotID: "snap-" + passID, ScannerID: scanner,
			Categories: []api.ScanCategory{api.ScanCategorySAST}, Trigger: api.ScanTriggerManual,
			Status: api.CodeScanStatusPending, TargetKind: api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
			CreatedAt: at,
		}
	}
	rawRes, err := json.Marshal(map[string]any{"findings": []api.SecurityFinding{}})
	testutil.FailErr(t, "marshal", err)

	// Seed opengrep complete and gitleaks owed (not yet bound).
	testutil.FailErr(t, "insert og", sqlStore.Runs.Insert(ctx, makeScan("scan-og", "opengrep", t0), nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim og", err)
	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, claimed, rawRes, nil, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize og", err)

	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
		Scanners: []string{"opengrep", "gitleaks"},
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: passID, CanonicalPath: rootPath, Scanners: []string{"opengrep", "gitleaks"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "bind og", sqlStore.FullPasses.BindFullPassScan(ctx, passID, "scan-og"))
	testutil.FailErr(t, "set gitleaks owed", sqlStore.Series.UpsertSeries(ctx, scanbase.SeriesRow{
		CanonicalPath: rootPath, ScannerID: "gitleaks", DesiredPassID: passID,
	}))

	svc := &Service{fullPasses: sqlStore.FullPasses}

	// On the first snapshot read, concurrently bind gitleaks's pending scan and
	// clear its obligation. With a single snapshot, recordProofsForPassPath still
	// sees gitleaks owed and must NOT publish a premature proof missing gitleaks.
	var once sync.Once
	var bindErr, clearErr error
	hook.onBeginRead = func(call int) {
		if call != 1 {
			return
		}
		once.Do(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if err := sqlStore.Runs.Insert(context.Background(), makeScan("scan-gl", "gitleaks", t0.Add(time.Second)), nil, ""); err != nil {
					bindErr = err
					return
				}
				bindErr = sqlStore.FullPasses.BindFullPassScan(context.Background(), passID, "scan-gl")
				clearErr = sqlStore.Series.UpsertSeries(context.Background(), scanbase.SeriesRow{
					CanonicalPath: rootPath, ScannerID: "gitleaks",
				})
			}()
			<-done
		})
	}

	testutil.FailErr(t, "recordProofsForPassPath", svc.recordProofsForPassPath(ctx, passID, rootPath, "", false))
	testutil.FailErr(t, "concurrent bind", bindErr)
	testutil.FailErr(t, "concurrent clear", clearErr)

	proofs, err := sqlStore.FullPasses.ListPassRootProofs(ctx, passID)
	testutil.FailErr(t, "list proofs", err)
	if len(proofs) != 0 {
		t.Fatalf("published premature proof while gitleaks was owed in snapshot: %+v", proofs)
	}
	if hook.calls.Load() != 1 {
		t.Errorf("recordProofsForPassPath opened %d read snapshots, want 1", hook.calls.Load())
	}
}

// TestWorkflowObligationFrozenRootReplacementWithRetainedFindingsAndInvalidProof
// proves that a real frozen-root pass with a replaced predecessor scan and a
// completed replacement scan holding an actual retained finding reaches
// complete through production proof verification (both via reconciliation and
// from stored proofs), while an invalid stored proof stays blocked.
func TestWorkflowObligationFrozenRootReplacementWithRetainedFindingsAndInvalidProof(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "proof-replacement-retained.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	dir := t.TempDir()
	rootPath, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	t0 := time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC)

	const (
		runID     = "run-proof-replace"
		sessionID = "sess-proof-replace"
		passID    = "pass-proof-replace"
		entryID   = int64(3)
	)
	testdbseed.InsertWorkflowRun(t, rawDB, runID, sessionID, testdbseed.DefaultProjectID)

	reqRoots := []scanbase.RequiredRoot{{
		RootID:        "root-1",
		Incarnation:   "inc-1",
		ProjectID:     testdbseed.DefaultProjectID,
		CanonicalPath: rootPath,
		Scanners:      []string{"lycaon-sast"},
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: passID, CanonicalPath: rootPath, Scanners: []string{"lycaon-sast"},
		Trigger: api.ScanTriggerPhaseEnter, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "bind pass requester", sqlStore.FullPasses.BindFullPassRequester(ctx, passID, scanbase.FullScanContext{
		WorkflowRunID: runID, WorkflowEntryID: entryID, SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID,
	}))

	makeScan := func(id string, created time.Time) api.CodeScan {
		return api.CodeScan{
			ID: id, AssessmentID: passID, CanonicalPath: rootPath,
			SourceSnapshotID: "snap-replace", ScannerID: "lycaon-sast",
			Categories: []api.ScanCategory{api.ScanCategorySAST},
			Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerPhaseEnter,
			TargetKind: api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: "lycaon-sast", Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
			CreatedAt: created,
		}
	}

	// 1. Predecessor scan bound to the pass and superseded.
	testutil.FailErr(t, "insert old scan", sqlStore.Runs.Insert(ctx, makeScan("scan-old-replaced", t0), nil, ""))
	testutil.FailErr(t, "bind old scan", sqlStore.FullPasses.BindFullPassScan(ctx, passID, "scan-old-replaced"))
	_, err = rawDB.ExecContext(ctx, `UPDATE code_scans SET status = 'superseded', error = 'superseded' WHERE id = 'scan-old-replaced'`)
	testutil.FailErr(t, "supersede old scan", err)

	// 2. Replacement scan completed with an actual retained finding in scan_finding_sets.
	retainedFinding := api.SecurityFinding{
		RuleID: "sast.sql-injection", Level: api.FindingLevelHigh, Message: "retained finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-retained-1"},
		Tool:         api.ToolDescriptor{DriverID: "lycaon-sast"},
		Locations:    []api.SecurityFindingLocation{{URI: "app/query.go", StartLine: 42}},
	}
	testutil.FailErr(t, "insert replacement scan", sqlStore.Runs.Insert(ctx, makeScan("scan-new-complete", t0.Add(time.Second)), nil, ""))
	testutil.FailErr(t, "bind replacement scan", sqlStore.FullPasses.BindFullPassScan(ctx, passID, "scan-new-complete"))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim replacement scan", err)
	won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
		FindingsCount: 1, Findings: []api.SecurityFinding{retainedFinding},
	})
	testutil.FailErr(t, "complete replacement scan", err)
	if !won {
		t.Fatal("MarkComplete lost for replacement scan")
	}
	testutil.FailErr(t, "save retained finding ingest", sqlStore.Findings.SaveIngest(ctx, "scan-new-complete", evidence.Record{
		Artifacts: map[string]any{
			"findings": []api.SecurityFinding{retainedFinding}, "findings_count": 1, "findings_stored": 1, "findings_merged": 1,
		},
	}))

	svc := &Service{
		fullPasses: sqlStore.FullPasses,
		RootVisible: func(context.Context, string, string) (bool, error) {
			return true, nil
		},
	}
	ob := &scanbase.WorkflowObligation{
		Reads:           sqlStore.Reads,
		Passes:          sqlStore.FullPasses,
		ReconcileProofs: svc.ReconcilePassRootProofs,
		Runs: func(context.Context, string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: runID, SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID}, nil
		},
		Params: func(context.Context, string, string, string) (map[string]any, error) {
			return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
		},
		EntryID: func(_ context.Context, _, phase string) (int64, bool, error) {
			if phase == "ingest" {
				return entryID, false, nil
			}
			return 0, false, nil
		},
	}

	// First status triggers ReconcileProofs and verifies against the exact
	// PassWithScans inputs (both bound scans + hydrated retained finding).
	got, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status with reconcile", err)
	if got.Status != api.ObligationStatusComplete {
		t.Fatalf("status with reconcile = %+v, want complete", got)
	}
	if scanIDs, _ := got.Detail["scan_ids"].([]string); len(scanIDs) != 1 || scanIDs[0] != "scan-new-complete" {
		t.Fatalf("entry status scan_ids = %v, want [scan-new-complete]", scanIDs)
	}

	// Second status verifies directly from the stored proofs without needing reconcile.
	ob.ReconcileProofs = nil
	gotStored, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status from stored proofs", err)
	if gotStored.Status != api.ObligationStatusComplete {
		t.Fatalf("status from stored proofs = %+v, want complete", gotStored)
	}

	// Tampered stored proof must stay blocked.
	_, err = rawDB.ExecContext(ctx, `UPDATE scan_pass_root_proofs SET result_digest = 'tampered-digest' WHERE pass_id = ?`, passID)
	testutil.FailErr(t, "tamper proof", err)
	blocked, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status with tampered proof", err)
	if blocked.Status != api.ObligationStatusFailed {
		t.Fatalf("tampered proof status = %+v, want failed", blocked)
	}
}

func supersessionProofScan(rootPath, id, assessmentID string, created time.Time) api.CodeScan {
	return api.CodeScan{
		ID: id, AssessmentID: assessmentID, CanonicalPath: rootPath,
		SourceSnapshotID: "snap-supersede", ScannerID: "lycaon-sast",
		Categories: []api.ScanCategory{api.ScanCategorySAST},
		Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerPhaseEnter,
		TargetKind: api.ScanTargetFull,
		ExecutionManifest: &api.ScanExecutionManifest{
			SchemaVersion: "v1", ScannerID: "lycaon-sast", Engine: "test", Driver: "test",
			ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
			FingerprintScheme: api.ScanFingerprintScheme,
		},
		ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
		SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
		CreatedAt: created,
	}
}

func retainedProofFinding(fp string) api.SecurityFinding {
	return api.SecurityFinding{
		RuleID: "sast.sql-injection", Level: api.FindingLevelHigh, Message: "retained finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: fp},
		Tool:         api.ToolDescriptor{DriverID: "lycaon-sast"},
		Locations:    []api.SecurityFindingLocation{{URI: "app/query.go", StartLine: 42}},
	}
}

func supersessionProofObligation(sqlStore *scanbase.SQLStore, runID, sessionID string, entryID int64) *scanbase.WorkflowObligation {
	svc := &Service{
		fullPasses: sqlStore.FullPasses,
		RootVisible: func(context.Context, string, string) (bool, error) {
			return true, nil
		},
	}
	return &scanbase.WorkflowObligation{
		Reads:           sqlStore.Reads,
		Passes:          sqlStore.FullPasses,
		ReconcileProofs: svc.ReconcilePassRootProofs,
		Runs: func(context.Context, string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: runID, SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID}, nil
		},
		Params: func(context.Context, string, string, string) (map[string]any, error) {
			return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
		},
		EntryID: func(_ context.Context, _, phase string) (int64, bool, error) {
			if phase == "ingest" {
				return entryID, false, nil
			}
			return 0, false, nil
		},
	}
}

func requireStoredWorkflowProofs(t *testing.T, storedProofs []scanbase.PassRootProof, revision, sessionID string) {
	t.Helper()
	if len(storedProofs) == 0 {
		t.Fatalf("stored proofs empty, want proofs with inventory_revision=%s", revision)
	}
	sawWorkflowAudience := false
	for _, p := range storedProofs {
		if p.InventoryRevision != revision || p.ProofDigest == "" {
			t.Fatalf("stored proof = %+v, want inventory_revision=%s and non-empty proof_digest", p, revision)
		}
		if p.Audience == sessionID+":workflow" {
			sawWorkflowAudience = true
		}
	}
	if !sawWorkflowAudience {
		t.Fatalf("stored proofs %+v missing workflow audience %s:workflow", storedProofs, sessionID)
	}
}

// TestWorkflowObligationPendingSupersessionHydrationAndEvidenceInvalidation
// exercises real pending supersession via MarkPendingSuperseded, independently
// verifies binding transfer and retained finding fingerprint hydration, and
// proves that changing retained evidence while preserving scan IDs and counts
// invalidates a stored proof independently of a malformed proof digest.
func TestWorkflowObligationPendingSupersessionHydrationAndEvidenceInvalidation(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "proof-supersession-hydration.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	dir := t.TempDir()
	rootPath, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	t0 := time.Date(2026, 4, 4, 12, 0, 0, 0, time.UTC)

	const (
		runID     = "run-proof-supersede"
		sessionID = "sess-proof-supersede"
		passID    = "pass-proof-supersede"
		oldScanID = "scan-old-pending"
		newScanID = "scan-new-complete"
		reuseKey  = "reuse-key-supersede-1"
		entryID   = int64(4)
	)
	testdbseed.InsertWorkflowRun(t, rawDB, runID, sessionID, testdbseed.DefaultProjectID)

	reqRoots := []scanbase.RequiredRoot{{
		RootID:        "root-1",
		Incarnation:   "inc-1",
		ProjectID:     testdbseed.DefaultProjectID,
		CanonicalPath: rootPath,
		Scanners:      []string{"lycaon-sast"},
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: passID, CanonicalPath: rootPath, Scanners: []string{"lycaon-sast"},
		Trigger: api.ScanTriggerPhaseEnter, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "bind pass requester", sqlStore.FullPasses.BindFullPassRequester(ctx, passID, scanbase.FullScanContext{
		WorkflowRunID: runID, WorkflowEntryID: entryID, SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID,
	}))

	// 1. Insert and complete a compatible replacement scan (not yet bound to the pass)
	// with an actual retained finding in scan_finding_sets.
	findingV1 := retainedProofFinding("fp-retained-v1")
	testutil.FailErr(t, "insert replacement scan", sqlStore.Runs.Insert(ctx, supersessionProofScan(rootPath, newScanID, "pass-prior-reusable", t0), nil, reuseKey))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim replacement scan", err)
	if claimed.ID != newScanID {
		t.Fatalf("claimed scan = %q, want %q", claimed.ID, newScanID)
	}
	wonComplete, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
		FindingsCount: 1, Findings: []api.SecurityFinding{findingV1},
	})
	testutil.FailErr(t, "complete replacement scan", err)
	if !wonComplete {
		t.Fatal("MarkComplete lost for replacement scan")
	}
	testutil.FailErr(t, "save retained finding v1", sqlStore.Findings.SaveIngest(ctx, newScanID, evidence.Record{
		Artifacts: map[string]any{
			"findings": []api.SecurityFinding{findingV1}, "findings_count": 1, "findings_stored": 1, "findings_merged": 1,
		},
	}))

	// 2. Insert pending predecessor scan bound to the pass.
	testutil.FailErr(t, "insert old scan", sqlStore.Runs.Insert(ctx, supersessionProofScan(rootPath, oldScanID, passID, t0.Add(time.Second)), nil, reuseKey))
	testutil.FailErr(t, "bind old scan", sqlStore.FullPasses.BindFullPassScan(ctx, passID, oldScanID))
	before, err := sqlStore.FullPasses.PassWithScans(ctx, passID)
	testutil.FailErr(t, "pass before supersession", err)
	if before == nil || len(before.Scans) != 1 || before.Scans[0].ID != oldScanID {
		t.Fatalf("pre-supersession bound scans = %+v, want [%s]", before, oldScanID)
	}

	// 3. Exercise real pending supersession via MarkPendingSuperseded and
	// independently observe old/new binding transfer and retained fingerprint hydration.
	wonSupersede, err := sqlStore.Runs.MarkPendingSuperseded(ctx, oldScanID, newScanID)
	testutil.FailErr(t, "MarkPendingSuperseded", err)
	if !wonSupersede {
		t.Fatal("MarkPendingSuperseded did not apply to pending predecessor scan")
	}

	oldScan, err := sqlStore.Reads.Get(ctx, oldScanID)
	testutil.FailErr(t, "get old scan", err)
	if oldScan == nil || oldScan.Status != api.CodeScanStatusSuperseded || oldScan.ReplacementScanID != newScanID {
		t.Fatalf("old scan after supersession = %+v, want status=superseded replacement=%s", oldScan, newScanID)
	}

	after, err := sqlStore.FullPasses.PassWithScans(ctx, passID)
	testutil.FailErr(t, "pass after supersession", err)
	if after == nil || len(after.Scans) != 1 || after.Scans[0].ID != newScanID {
		t.Fatalf("post-supersession bound scans = %+v, want only [%s]", after, newScanID)
	}
	if len(after.Scans[0].Findings) != 1 || after.Scans[0].Findings[0].Fingerprints.Primary != "fp-retained-v1" {
		t.Fatalf("hydrated findings on transferred scan = %+v, want primary fingerprint fp-retained-v1", after.Scans[0].Findings)
	}

	revWithV1, err := scanfindings.InventoryRevision(after.Scans)
	testutil.FailErr(t, "inventory revision with v1", err)
	scansWithoutFindings := append([]api.CodeScan(nil), after.Scans...)
	scansWithoutFindings[0].Findings = nil
	revWithoutFindings, err := scanfindings.InventoryRevision(scansWithoutFindings)
	testutil.FailErr(t, "inventory revision without findings", err)
	if revWithV1 == revWithoutFindings {
		t.Fatalf("inventory revision did not reflect hydrated retained finding: %s", revWithV1)
	}

	ob := supersessionProofObligation(sqlStore, runID, sessionID, entryID)
	got, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status with reconcile", err)
	if got.Status != api.ObligationStatusComplete {
		t.Fatalf("status with reconcile = %+v, want complete", got)
	}
	if scanIDs, _ := got.Detail["scan_ids"].([]string); len(scanIDs) != 1 || scanIDs[0] != newScanID {
		t.Fatalf("entry status scan_ids = %v, want [%s]", scanIDs, newScanID)
	}

	storedProofs, err := sqlStore.FullPasses.ListPassRootProofs(ctx, passID)
	testutil.FailErr(t, "list stored proofs", err)
	requireStoredWorkflowProofs(t, storedProofs, revWithV1, sessionID)

	// Verify directly from stored proofs without reconciliation.
	ob.ReconcileProofs = nil
	gotStored, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status from stored proofs", err)
	if gotStored.Status != api.ObligationStatusComplete {
		t.Fatalf("status from stored proofs = %+v, want complete", gotStored)
	}

	// 4. Preserve scan IDs and FindingsCount (1) while changing retained finding
	// evidence in scan_finding_entries; stored proof digest remains intact, yet
	// verification fails with inventory_revision_mismatch.
	findingSetID := after.Scans[0].FindingSetID
	if findingSetID == "" {
		t.Fatal("expected non-empty FindingSetID on completed replacement scan")
	}
	findingV1Raw, err := json.Marshal(findingV1)
	testutil.FailErr(t, "marshal finding v1", err)
	findingV2Raw, err := json.Marshal(retainedProofFinding("fp-retained-v2"))
	testutil.FailErr(t, "marshal finding v2", err)
	_, err = rawDB.ExecContext(ctx, `UPDATE scan_finding_entries SET finding_json = ? WHERE finding_set_id = ? AND ordinal = 0`, string(findingV2Raw), findingSetID)
	testutil.FailErr(t, "update retained finding v2", err)
	afterDrift, err := sqlStore.FullPasses.PassWithScans(ctx, passID)
	testutil.FailErr(t, "pass after evidence change", err)
	if len(afterDrift.Scans) != 1 || afterDrift.Scans[0].ID != newScanID || afterDrift.Scans[0].FindingsCount != 1 ||
		len(afterDrift.Scans[0].Findings) != 1 || afterDrift.Scans[0].Findings[0].Fingerprints.Primary != "fp-retained-v2" {
		t.Fatalf("drifted scan = %+v, want same id/count with fp-retained-v2", afterDrift.Scans)
	}
	drifted, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status after evidence change", err)
	if drifted.Status != api.ObligationStatusFailed || !strings.Contains(drifted.Error, "inventory_revision_mismatch") {
		t.Fatalf("evidence-changed status = %+v, want failed with inventory_revision_mismatch", drifted)
	}

	// Restore original retained evidence and confirm stored proof is valid again
	// before independently testing malformed proof digest invalidation.
	_, err = rawDB.ExecContext(ctx, `UPDATE scan_finding_entries SET finding_json = ? WHERE finding_set_id = ? AND ordinal = 0`, string(findingV1Raw), findingSetID)
	testutil.FailErr(t, "restore retained finding v1", err)
	restored, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status after evidence restore", err)
	if restored.Status != api.ObligationStatusComplete {
		t.Fatalf("restored status = %+v, want complete", restored)
	}

	// 5. Independently test malformed proof digest with unchanged valid evidence.
	_, err = rawDB.ExecContext(ctx, `UPDATE scan_pass_root_proofs SET proof_digest = 'malformed-proof-digest' WHERE pass_id = ?`, passID)
	testutil.FailErr(t, "corrupt proof_digest", err)
	malformed, err := ob.Status(ctx, runID, "ingest")
	testutil.FailErr(t, "status with malformed proof digest", err)
	if malformed.Status != api.ObligationStatusFailed || !strings.Contains(malformed.Error, "invalid_digest") {
		t.Fatalf("malformed proof digest status = %+v, want failed with invalid_digest", malformed)
	}
}
