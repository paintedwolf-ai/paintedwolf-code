package conditions_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type staticSourceSnapshot struct {
	id  string
	err error
}

func (s staticSourceSnapshot) SourceSnapshotID(context.Context, string) (string, error) {
	return s.id, s.err
}

type stubScanLedger struct {
	inflight map[string]*api.CodeScan
	complete map[string]*api.CodeScan
	latest   *api.CodeScan
}

func (s stubScanLedger) LatestRequiredScanForSession(context.Context, string) (*api.CodeScan, error) {
	return s.latest, nil
}

func scanKey(sessionID, snapshotID string, categories []api.ScanCategory) string {
	cats := ""
	for _, c := range categories {
		cats += string(c) + ","
	}
	return sessionID + "/" + snapshotID + "/" + cats
}

func completeSecurityArtifacts(snapshotID string) map[string]any {
	return map[string]any{
		"head_sha":              snapshotID,
		"source_snapshot_id":    snapshotID,
		"sarif_statistics":      map[string]any{"total": 0},
		"coverage_status":       "complete",
		"execution_fingerprint": "test-fingerprint",
		"fingerprint_scheme":    "test-v1",
	}
}

func (s stubScanLedger) FindInFlightForSessionSnapshot(_ context.Context, sessionID, snapshotID string, categories []api.ScanCategory, _ []string) (*api.CodeScan, error) {
	if s.inflight == nil {
		return nil, nil
	}
	return s.inflight[scanKey(sessionID, snapshotID, categories)], nil
}

func (s stubScanLedger) LatestCompleteForSessionSnapshot(_ context.Context, sessionID, snapshotID string, categories []api.ScanCategory) (*api.CodeScan, error) {
	if s.complete == nil {
		return nil, nil
	}
	return s.complete[scanKey(sessionID, snapshotID, categories)], nil
}

func scanDomainDeps(ledger stubScanLedger, ev stubEvidence) conditions.RegistryDeps {
	cats := []api.ScanCategory{api.ScanCategorySecurity, api.ScanCategorySecret}
	return conditions.RegistryDeps{
		SessionWorkIDs: func(context.Context, string) ([]string, error) {
			return []string{"leg-1"}, nil
		},
		Evidence:                ev,
		ScanLedger:              ledger,
		SourceSnapshots:         staticSourceSnapshot{id: "head-1"},
		ScanProactiveCategories: cats,
		PlanCloseout: func(context.Context, string) (bool, error) {
			return true, nil
		},
	}
}

func TestScanPendingAndStale(t *testing.T) {
	ledger := stubScanLedger{
		latest: &api.CodeScan{ID: "scan-run", Status: api.CodeScanStatusRunning},
	}
	reg, err := conditions.NewDefaultRegistry(scanDomainDeps(ledger, nil))
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{Ctx: context.Background(), SessionID: "sess-1", ProjectDir: "/tmp/p"}

	ok, err := reg.Evaluate("scan_pending", ec)
	if err != nil || !ok {
		t.Fatalf("scan_pending = %v err=%v", ok, err)
	}
	ok, err = reg.Evaluate("scan_stale", ec)
	if err != nil || ok {
		t.Fatalf("scan_stale while pending = %v err=%v want false", ok, err)
	}

	ledger.latest = nil
	reg, err = conditions.NewDefaultRegistry(scanDomainDeps(ledger, nil))
	testutil.FailErr(t, "build conditions registry", err)
	ok, err = reg.Evaluate("scan_pending", ec)
	if err != nil || ok {
		t.Fatalf("scan_pending without inflight = %v err=%v", ok, err)
	}
	ok, err = reg.Evaluate("scan_stale", ec)
	if err != nil || ok {
		t.Fatalf("scan_stale without obligation = %v err=%v want false", ok, err)
	}
}

func TestRequiredScansEnqueued(t *testing.T) {
	ledger := stubScanLedger{
		latest: &api.CodeScan{ID: "scan-done", Status: api.CodeScanStatusComplete},
	}
	reg, err := conditions.NewDefaultRegistry(scanDomainDeps(ledger, nil))
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{Ctx: context.Background(), SessionID: "sess-1", ProjectDir: "/tmp/p"}

	ok, err := reg.Evaluate("required_scans_enqueued", ec)
	if err != nil || !ok {
		t.Fatalf("required_scans_enqueued = %v err=%v", ok, err)
	}

	regEmpty, err := conditions.NewDefaultRegistry(scanDomainDeps(stubScanLedger{}, nil))
	testutil.FailErr(t, "build conditions registry", err)
	ok, err = regEmpty.Evaluate("required_scans_enqueued", ec)
	if err != nil || !ok {
		t.Fatalf("required_scans_enqueued empty = %v err=%v want true", ok, err)
	}
}

func TestLintGatePassed(t *testing.T) {
	lintKey := scanKey("sess-1", "head-1", []api.ScanCategory{api.ScanCategoryLint})
	ledger := stubScanLedger{
		complete: map[string]*api.CodeScan{
			lintKey: {
				ID:     "lint-1",
				Status: api.CodeScanStatusComplete,
				Guidance: []api.ScanGuidanceSummary{{
					Severity: "warning",
				}},
			},
		},
	}
	reg, err := conditions.NewDefaultRegistry(scanDomainDeps(ledger, nil))
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{Ctx: context.Background(), SessionID: "sess-1", ProjectDir: "/tmp/p"}
	ok, err := reg.Evaluate("lint_gate_passed", ec)
	if err != nil || !ok {
		t.Fatalf("lint_gate_passed = %v err=%v", ok, err)
	}

	ledger.complete[lintKey].Guidance = []api.ScanGuidanceSummary{{Severity: "error"}}
	ok, err = reg.Evaluate("lint_gate_passed", ec)
	if err != nil || ok {
		t.Fatalf("lint_gate_passed with error guidance = %v err=%v want false", ok, err)
	}
}

func TestToolIsScanPack(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	// The row, and the released name under which a project's own rules are asked.
	for _, name := range []string{"scan_requests.insert", "scan_pack"} {
		if ok, err := reg.Evaluate("tool_is_scan_pack", conditions.EvalContext{ToolName: name}); err != nil || !ok {
			t.Fatalf("tool_is_scan_pack = %v for %s, err=%v", ok, name, err)
		}
	}
	ok, err := reg.Evaluate("tool_is_scan_pack", conditions.EvalContext{ToolName: "scan_query"})
	if err != nil || ok {
		t.Fatalf("tool_is_scan_pack must not match drill-down tools: ok=%v err=%v", ok, err)
	}
}

func TestEvidencePassedSecurityUsesScanLedger(t *testing.T) {
	ledger := stubScanLedger{
		latest: &api.CodeScan{ID: "sec-1", Status: api.CodeScanStatusComplete, SourceSnapshotID: "head-1"},
	}
	ev := stubEvidence{
		"sess-1/scan:sec-1/security": {
			GateType:    string(evidence.GateTypeSecurity),
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts:   completeSecurityArtifacts("head-1"),
		},
	}
	reg, err := conditions.NewDefaultRegistry(scanDomainDeps(ledger, ev))
	testutil.FailErr(t, "build conditions registry", err)
	ec := conditions.EvalContext{Ctx: context.Background(), SessionID: "sess-1", ProjectDir: "/tmp/p"}

	ok, err := reg.Evaluate("evidence_passed:security", ec)
	if err != nil || !ok {
		t.Fatalf("evidence_passed:security = %v err=%v", ok, err)
	}
	ok, err = reg.Evaluate("evidence_missing:security", ec)
	if err != nil || ok {
		t.Fatalf("evidence_missing:security = %v err=%v want false", ok, err)
	}

	ev["sess-1/scan:sec-1/security"] = &evidence.Record{
		GateType:    string(evidence.GateTypeSecurity),
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts:   completeSecurityArtifacts("stale-head"),
	}
	ok, err = reg.Evaluate("evidence_passed:security", ec)
	if err != nil || ok {
		t.Fatalf("stale head security = %v err=%v want false", ok, err)
	}
}

func TestHumanApprovalConditionMatchesChangedAndReadError(t *testing.T) {
	const planBody = "---\ntitle: Approved Plan\n---\n\n## Goal\nship it\n"
	sum := sha256.Sum256([]byte(planBody))
	storedHash := hex.EncodeToString(sum[:])

	content := planBody
	var readErr error
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			if readErr != nil {
				return "", readErr
			}
			return content, nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)

	ec := conditions.EvalContext{
		Ctx:                        context.Background(),
		ProjectDir:                 "/tmp/p",
		Phase:                      "approve",
		PhaseDeclaresHumanApproval: true,
		Vars: map[string]any{
			"human_approval": map[string]any{
				"issued":         true,
				"blueprint_path": "plan.md",
				"blueprint_hash": storedHash,
			},
		},
	}

	ok, err := reg.Evaluate("human_approval", ec)
	if err != nil || !ok {
		t.Fatalf("issued matching human_approval = (%v, %v), want (true, nil)", ok, err)
	}

	content = planBody + "\nmodified after approval\n"
	ok, err = reg.Evaluate("human_approval", ec)
	if err != nil || ok {
		t.Fatalf("changed blueprint human_approval = (%v, %v), want (false, nil)", ok, err)
	}

	boom := errors.New("blueprint read failed")
	readErr = boom
	ok, err = reg.Evaluate("human_approval", ec)
	if !errors.Is(err, boom) || ok {
		t.Fatalf("read error human_approval = (%v, %v), want (false, %v)", ok, err, boom)
	}
}

func TestScanConditionsAgainstRealSQLiteStore(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "scan_conditions_real.db")
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-1", "sess-sql", testdbseed.DefaultProjectID)

	store := scan.NewSQLStore(sqlDB)
	categories := []api.ScanCategory{api.ScanCategorySecurity, api.ScanCategorySecret}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	_, err := sqlDB.ExecContext(context.Background(), `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-sql-1', ?, 'sess-sql', 'implementer', 'complete', 'p', 'b', ?)
	`, testdbseed.DefaultProjectID, nowStr)
	testutil.FailErr(t, "insert worker job", err)

	scanRec := api.CodeScan{
		ID:               "scan-real-1",
		CanonicalPath:    "/tmp/project",
		Categories:       categories,
		Status:           api.CodeScanStatusComplete,
		SessionID:        "sess-sql",
		HeadSHA:          "head-sql-1",
		SourceSnapshotID: "head-sql-1",
		CreatedAt:        now,
		CompletedAt:      &now,
	}
	testutil.FailErr(t, "store.Runs.Insert", store.Runs.Insert(context.Background(), scanRec, nil, ""))
	testutil.FailErr(t, "store.Findings.SaveIngest", store.Findings.SaveIngest(context.Background(), scanRec.ID, evidence.Record{
		Artifacts: map[string]any{
			"guidance": []api.ScanGuidanceSummary{{Severity: "medium", Message: "ok"}},
		},
	}))
	_, err = sqlDB.ExecContext(context.Background(), `
		INSERT INTO landed_changes (id, worker_job_id, canonical_path, delegation_id, workflow_run_id, changed_paths_json, deleted_paths_json, scan_required, scan_id, created_at)
		VALUES ('lc-sql-1', 'job-sql-1', '/tmp/project', 'sess-sql', 'run-1', '["a.go"]', '[]', 1, 'scan-real-1', ?)
	`, nowStr)
	testutil.FailErr(t, "insert required landed change", err)

	ec := conditions.EvalContext{Ctx: context.Background(), SessionID: "sess-sql", ProjectDir: "/tmp/project"}
	evKey := "sess-sql/scan:scan-real-1/security"

	// Matching evidence satisfies baseline, freshness, and no-critical checks.
	ev := stubEvidence{
		evKey: {
			GateType:    string(evidence.GateTypeSecurity),
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts:   completeSecurityArtifacts("head-sql-1"),
		},
	}
	deps := scanDomainDeps(stubScanLedger{}, ev)
	deps.ScanLedger = store.Reads
	deps.SourceSnapshots = staticSourceSnapshot{id: "head-sql-1"}
	reg, err := conditions.NewDefaultRegistry(deps)
	testutil.FailErr(t, "build conditions registry", err)
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"baseline_scan_complete", true},
		{"security_evidence_fresh", true},
		{"no_critical_findings", true},
		{"scan_stale", false},
	} {
		ok, evalErr := reg.Evaluate(tc.id, ec)
		if evalErr != nil || ok != tc.want {
			t.Fatalf("matching %s = (%v, %v), want (%v, nil)", tc.id, ok, evalErr, tc.want)
		}
	}

	// Stale evidence (mismatched snapshot) fails freshness and marks scan_stale.
	ev[evKey] = &evidence.Record{
		GateType:    string(evidence.GateTypeSecurity),
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts:   completeSecurityArtifacts("head-sql-stale"),
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"security_evidence_fresh", false},
		{"scan_stale", true},
	} {
		ok, evalErr := reg.Evaluate(tc.id, ec)
		if evalErr != nil || ok != tc.want {
			t.Fatalf("stale %s = (%v, %v), want (%v, nil)", tc.id, ok, evalErr, tc.want)
		}
	}

	// Missing evidence for the required landing fails freshness and marks scan_stale.
	delete(ev, evKey)
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"security_evidence_fresh", false},
		{"scan_stale", true},
	} {
		ok, evalErr := reg.Evaluate(tc.id, ec)
		if evalErr != nil || ok != tc.want {
			t.Fatalf("missing %s = (%v, %v), want (%v, nil)", tc.id, ok, evalErr, tc.want)
		}
	}
}
