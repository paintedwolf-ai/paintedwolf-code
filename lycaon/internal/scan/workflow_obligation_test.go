package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/prompts"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkflowScanLedger struct {
	scans  []api.CodeScan
	passes []FullPass
	err    error
}

func (s stubWorkflowScanLedger) ListByWorkflowRunID(context.Context, string) ([]api.CodeScan, error) {
	return append([]api.CodeScan(nil), s.scans...), s.err
}

func (s stubWorkflowScanLedger) FullPassesForWorkflowRun(context.Context, string) ([]FullPass, error) {
	return append([]FullPass(nil), s.passes...), s.err
}

func (s stubWorkflowScanLedger) FullPassesForWorkflowEntry(ctx context.Context, runID string, _ int64) ([]FullPass, error) {
	return s.FullPassesForWorkflowRun(ctx, runID)
}

func (s stubWorkflowScanLedger) RequiredRootsForPass(_ context.Context, passID string) ([]RequiredRoot, bool, error) {
	if s.err != nil {
		return nil, false, s.err
	}
	for _, p := range s.passes {
		if p.ID == passID && len(p.RequiredRoots) > 0 {
			return append([]RequiredRoot(nil), p.RequiredRoots...), true, nil
		}
	}
	return nil, false, nil
}

func (s stubWorkflowScanLedger) PassWithScans(_ context.Context, passID string) (*PassWithScans, error) {
	if s.err != nil {
		return nil, s.err
	}
	for _, p := range s.passes {
		if p.ID == passID {
			var scans []api.CodeScan
			for _, sc := range s.scans {
				if sc.AssessmentID == passID {
					scans = append(scans, sc)
				}
			}
			return &PassWithScans{
				Pass:  PassRecord{PassID: p.ID, HasFrozenRoots: false},
				Scans: scans,
			}, nil
		}
	}
	return nil, nil
}

func (s stubWorkflowScanLedger) ListPassRootProofs(context.Context, string) ([]PassRootProof, error) {
	return nil, s.err
}

func TestWorkflowObligationValidateParams(t *testing.T) {
	obligation := NewWorkflowObligationSpec()
	for _, tc := range []struct {
		name   string
		params map[string]any
		valid  bool
	}{
		{name: "categories", params: map[string]any{"categories": []any{"security"}}, valid: true},
		{name: "missing categories", params: map[string]any{}},
		{name: "empty categories", params: map[string]any{"categories": []any{}}},
		{name: "unknown parameter", params: map[string]any{"categories": []any{"security"}, "mode": "fast"}},
		{name: "unknown category", params: map[string]any{"categories": []any{"unknown"}}},
		{name: "non-string category", params: map[string]any{"categories": []any{1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := obligation.ValidateParams(tc.params)
			if (err == nil) != tc.valid {
				t.Fatalf("ValidateParams error = %v, valid = %v", err, tc.valid)
			}
		})
	}
}

func TestWorkflowObligationStatusCountsThePassItAskedFor(t *testing.T) {
	complete := api.CodeScan{ScannerID: "lycaon-sca", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete}
	for _, tc := range []struct {
		name      string
		scans     []api.CodeScan
		phase     api.FullPassMemberPhase
		want      string
		wantError string
	}{
		{name: "waiting with no scans yet", phase: api.FullPassMemberWaitingForScanner, want: api.ObligationStatusPending},
		{name: "waiting beside a finished member", scans: []api.CodeScan{complete}, phase: api.FullPassMemberWaitingForPass, want: api.ObligationStatusPending},
		{
			name: "member that never started", scans: []api.CodeScan{complete}, phase: api.FullPassMemberNotStarted,
			want: api.ObligationStatusFailed, wantError: "scanner(s) lycaon-sast did not start",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass := FullPass{ID: "pass-1", Members: []FullPassMember{
				{ScannerID: "lycaon-sca", Phase: api.FullPassMemberStarted, Scan: &complete},
				{ScannerID: "lycaon-sast", Phase: tc.phase},
			}}
			obligation := &WorkflowObligation{
				Reads: stubWorkflowScanLedger{scans: tc.scans, passes: []FullPass{pass}}, Passes: stubWorkflowScanLedger{scans: tc.scans, passes: []FullPass{pass}},
				Params: func(context.Context, string, string, string) (map[string]any, error) {
					return map[string]any{"categories": []any{"security"}, "full": true}, nil
				},
			}
			got, err := obligation.Status(context.Background(), "run-1", "ingest")
			testutil.FailErr(t, "status", err)
			if got.Status != tc.want || got.Error != tc.wantError {
				t.Fatalf("status = %#v", got)
			}
			if tc.want == api.ObligationStatusPending {
				if pending, _ := got.Detail["engines_pending"].([]string); len(pending) != 1 || pending[0] != "lycaon-sast" {
					t.Fatalf("engines_pending = %#v", got.Detail["engines_pending"])
				}
			}
		})
	}
}

func TestWorkflowObligationStatus(t *testing.T) {
	tests := []struct {
		name       string
		scans      []api.CodeScan
		wantStatus string
		wantError  string
		findings   int
		terminal   int
	}{
		{name: "empty", wantStatus: api.ObligationStatusEmpty},
		{
			name: "pending",
			scans: []api.CodeScan{
				{ScannerID: "sast", Status: api.CodeScanStatusRunning, FindingsCount: 2},
				{ScannerID: "secrets", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, FindingsCount: 1},
			},
			wantStatus: api.ObligationStatusPending,
			findings:   3,
			terminal:   1,
		},
		{
			name: "unrecognized status counts as terminal while peers run",
			scans: []api.CodeScan{
				{ID: "new", Status: "future", CoverageStatus: api.ScanCoverageComplete, FindingsCount: 3},
				{ID: "active", Status: api.CodeScanStatusRunning, FindingsCount: 1},
			},
			wantStatus: api.ObligationStatusPending, findings: 4, terminal: 1,
		},
		{
			name: "successful peers cannot authorize unrecognized status",
			scans: []api.CodeScan{
				{ID: "done", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, FindingsCount: 1},
				{ID: "new", Status: "future", CoverageStatus: api.ScanCoverageComplete, FindingsCount: 3},
			},
			wantStatus: api.ObligationStatusFailed, wantError: `unknown code scan status "future" for new`, findings: 4, terminal: 2,
		},
		{
			name: "failed",
			scans: []api.CodeScan{
				{Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, FindingsCount: 2},
				{Status: api.CodeScanStatusFailed, Error: "scanner unavailable"},
			},
			wantStatus: api.ObligationStatusFailed,
			wantError:  "scanner unavailable",
			findings:   2,
			terminal:   2,
		},
		{
			name:       "complete",
			scans:      []api.CodeScan{{Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, FindingsCount: 4}},
			wantStatus: api.ObligationStatusComplete,
			findings:   4,
			terminal:   1,
		},
		{
			name:       "missing coverage",
			scans:      []api.CodeScan{{ScannerID: "sast", Status: api.CodeScanStatusComplete}},
			wantStatus: api.ObligationStatusFailed,
			wantError:  "scanner sast coverage is ",
			terminal:   1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obligation := &WorkflowObligation{
				Reads: stubWorkflowScanLedger{scans: tt.scans}, Passes: stubWorkflowScanLedger{scans: tt.scans},
				Params: func(context.Context, string, string, string) (map[string]any, error) {
					return map[string]any{"categories": []any{"security"}, "full": true}, nil
				},
			}
			got, err := obligation.Status(context.Background(), "run-1", "ingest")
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if got.Status != tt.wantStatus || got.Error != tt.wantError {
				t.Fatalf("status = %#v", got)
			}
			if len(tt.scans) == 0 {
				return
			}
			if got.Detail["findings_count"] != tt.findings || got.Detail["scans_terminal"] != tt.terminal {
				t.Fatalf("detail = %#v", got.Detail)
			}
			if ids, ok := got.Detail["scan_ids"].([]string); !ok || len(ids) != len(tt.scans) {
				t.Fatalf("run-bound scan_ids = %#v", got.Detail["scan_ids"])
			}
			if rows, ok := got.Detail["per_scan"].([]map[string]any); !ok || len(rows) != len(tt.scans) {
				t.Fatalf("run-bound per_scan = %#v", got.Detail["per_scan"])
			}
		})
	}
}

func TestWorkflowEvidenceDigest(t *testing.T) {
	digest := WorkflowEvidenceDigest(stubWorkflowScanLedger{scans: []api.CodeScan{{
		ID: "scan-1", Status: api.CodeScanStatusFailed, FindingsCount: 2, Error: "scanner unavailable",
	}}})(context.Background(), "run-1")
	want := "## Scan ledger\n- `scan-1` failed · 2 finding(s) · scanner unavailable"
	if digest != want {
		t.Fatalf("digest = %q, want %q", digest, want)
	}
}

func TestWorkflowWorkerScanDigestSeparatesBoundAndQueryableScans(t *testing.T) {
	var ledger stubWorkflowScanLedger
	var bound, queryable []string
	check := func() {
		t.Helper()
		digest, err := WorkflowWorkerScanDigest(t.Context(), ledger, "run-1")
		testutil.FailErr(t, "workflow worker scan digest", err)
		var data struct {
			Run       string   `json:"workflow_run_id"`
			Bound     []string `json:"bound_scan_ids"`
			Queryable []string `json:"scan_ids"`
			Scans     []struct {
				ID        string                 `json:"scan_id"`
				Status    api.CodeScanStatus     `json:"execution_status"`
				Coverage  api.ScanCoverageStatus `json:"coverage_status"`
				Available bool                   `json:"result_available"`
				Count     int                    `json:"findings_count"`
			} `json:"scans"`
			Omitted int `json:"omitted_scans"`
		}
		testutil.FailErr(t, "read scan facts", json.Unmarshal([]byte(strings.Join(digest, "\n")), &data))
		if data.Run != "run-1" || data.Bound == nil || !slices.Equal(data.Bound, bound) || !slices.Equal(data.Queryable, queryable) {
			t.Fatalf("workflow evidence = %+v, want bound %v, queryable %v", data, bound, queryable)
		}
		if len(data.Scans)+data.Omitted != len(bound) || len(data.Scans) != min(len(bound), workerScanDigestMaxLines) {
			t.Fatalf("unaccounted bound scans: %+v", data)
		}
		for i, row := range data.Scans {
			input := ledger.scans[i]
			if row.ID != input.ID || row.Status != input.Status || row.Coverage != input.CoverageStatus ||
				row.Available != slices.Contains(queryable, row.ID) || row.Count != input.FindingsCount {
				t.Fatalf("scan facts = %+v for %+v", row, input)
			}
		}
	}
	check()
	for _, status := range api.AllCodeScanStatusValues() {
		id := string(status)
		ledger.scans = append(ledger.scans, api.CodeScan{
			ID: id, Status: status, CoverageStatus: api.ScanCoveragePartial, FindingsCount: 226, FindingsStored: new(3),
		})
		bound = append(bound, id)
		if status == api.CodeScanStatusComplete {
			queryable = append(queryable, id)
		}
		check()
	}
	for i := range workerScanDigestMaxLines {
		id := fmt.Sprintf("completed-%d", i)
		ledger.scans = append(ledger.scans, api.CodeScan{ID: id, Status: api.CodeScanStatusComplete})
		bound = append(bound, id)
		queryable = append(queryable, id)
	}
	check()
}

func TestWorkflowWorkerScanDigestPropagatesLedgerFailure(t *testing.T) {
	want := errors.New("ledger unavailable")
	_, err := WorkflowWorkerScanDigest(t.Context(), stubWorkflowScanLedger{err: want}, "run-1")
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestWorkflowObligationReportsLookupErrors(t *testing.T) {
	for _, step := range []string{"params", "run", "project"} {
		t.Run(step, func(t *testing.T) {
			lookupErr := errors.New("lookup unavailable")
			obligation := &WorkflowObligation{
				Reads: stubWorkflowScanLedger{}, Passes: stubWorkflowScanLedger{}, History: authorityTestStore(t).Findings,
				Params: func(context.Context, string, string, string) (map[string]any, error) {
					if step == "params" {
						return nil, lookupErr
					}
					return map[string]any{"categories": []any{"security"}}, nil
				},
				Runs: func(context.Context, string) (*api.WorkflowRun, error) {
					if step == "run" {
						return nil, lookupErr
					}
					return &api.WorkflowRun{ProjectID: "project"}, nil
				},
				Projects: func(context.Context, string) (string, error) { return "", lookupErr },
			}
			_, err := obligation.Status(t.Context(), "run", "ingest")
			if !errors.Is(err, lookupErr) {
				t.Fatalf("lookup error = %v, want %v", err, lookupErr)
			}
		})
	}
}

type frozenPassLedger struct {
	stubWorkflowScanLedger
}

func (l frozenPassLedger) PassWithScans(_ context.Context, passID string) (*PassWithScans, error) {
	if passID != "pass-1" {
		return nil, nil
	}
	var scans []api.CodeScan
	for _, sc := range l.scans {
		if sc.AssessmentID == passID {
			scans = append(scans, sc)
		}
	}
	return &PassWithScans{
		Pass:  PassRecord{PassID: "pass-1", HasFrozenRoots: true, RequiredRoots: []RequiredRoot{{RootID: "root-a"}}},
		Scans: scans,
	}, nil
}

// The gate decides from what it read. An unread run or proof is neither a
// failed scan nor a completed one.
func TestWorkflowGateReportsWhatItCouldNotRead(t *testing.T) {
	scan := api.CodeScan{
		ID: "scan-1", ScannerID: "lycaon-sast", AssessmentID: "pass-1",
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete,
	}
	baseLedger := frozenPassLedger{stubWorkflowScanLedger{scans: []api.CodeScan{scan}, passes: []FullPass{{ID: "pass-1"}}}}
	unread := errors.New("unread")
	for _, step := range []string{"run", "proofs", "first_proof_read", "second_proof_read"} {
		t.Run(step, func(t *testing.T) {
			var passes WorkflowPassReader = baseLedger
			switch step {
			case "first_proof_read":
				passes = &failingProofReadLedger{frozenPassLedger: baseLedger, failOnCall: 1, err: unread}
			case "second_proof_read":
				passes = &failingProofReadLedger{frozenPassLedger: baseLedger, failOnCall: 2, err: unread}
			}
			reconcile := func(context.Context, string) error { return nil }
			if step == "proofs" {
				reconcile = func(context.Context, string) error { return unread }
			}
			obligation := &WorkflowObligation{
				Reads: baseLedger, Passes: passes,
				Params: func(context.Context, string, string, string) (map[string]any, error) {
					return map[string]any{"categories": []any{"security"}, "full": true}, nil
				},
				Runs: func(context.Context, string) (*api.WorkflowRun, error) {
					if step == "run" {
						return nil, unread
					}
					return &api.WorkflowRun{SessionID: "sess-a"}, nil
				},
				ReconcileProofs: reconcile,
			}
			if got, err := obligation.Status(t.Context(), "run-1", "ingest"); !errors.Is(err, unread) {
				t.Fatalf("status = %+v, err = %v, want the failed read", got, err)
			}
		})
	}
}

type failingProofReadLedger struct {
	frozenPassLedger
	calls      int
	failOnCall int
	err        error
}

func (l *failingProofReadLedger) ListPassRootProofs(ctx context.Context, passID string) ([]PassRootProof, error) {
	l.calls++
	if l.calls == l.failOnCall {
		return nil, l.err
	}
	return l.frozenPassLedger.ListPassRootProofs(ctx, passID)
}

// A phase scans every folder of its project, or says why it could not.
func TestPhaseEntryDoesNotScanPartOfAnUnreadProject(t *testing.T) {
	unread := errors.New("projects unread")
	full := &recordedFullScan{}
	obligation := &WorkflowObligation{
		Full:         full,
		ProjectRoots: func(context.Context, string) ([]string, error) { return nil, unread },
	}
	err := obligation.OnPhaseEnter(t.Context(), &api.WorkflowRun{ID: "run-1", ProjectID: "project-1"}, 1, t.TempDir(),
		map[string]any{"categories": []any{"security"}, "full": true})
	if !errors.Is(err, unread) || full.calls != 0 {
		t.Fatalf("err = %v after %d requests, want the failed read and none", err, full.calls)
	}
}

type recordedFullScan struct{ calls int }

func (r *recordedFullScan) RequestFull(context.Context, string, []string, api.ScanTrigger, FullScanContext) (FullPass, error) {
	r.calls++
	return FullPass{}, nil
}

// The phase note follows the newest pass the run is bound to: the one its
// latest phase entry requested or joined.
func TestWorkflowObligationExplainFullPassNamesNewestPass(t *testing.T) {
	obligation := &WorkflowObligation{Reads: stubWorkflowScanLedger{passes: []FullPass{{ID: "pass-new"}, {ID: "pass-old"}}}, Passes: stubWorkflowScanLedger{passes: []FullPass{{ID: "pass-new"}, {ID: "pass-old"}}}}
	run := &api.WorkflowRun{ID: "run-1", ProjectID: "project-1"}
	full := map[string]any{"categories": []any{"security"}, "full": true}

	progress, err := obligation.ExplainFullPass(context.Background(), run, full)
	testutil.FailErr(t, "explain progress", err)
	if progress == nil || progress.AssessmentID != "pass-new" || progress.ProjectID != "project-1" {
		t.Fatalf("pass = %+v", progress)
	}

	for name, tc := range map[string]struct {
		run    *api.WorkflowRun
		params map[string]any
		ledger stubWorkflowScanLedger
	}{
		"delta obligation":    {run: run, params: map[string]any{"categories": []any{"security"}}, ledger: obligation.Passes.(stubWorkflowScanLedger)},
		"no bound pass":       {run: run, params: full},
		"run with no project": {run: &api.WorkflowRun{ID: "run-1"}, params: full, ledger: obligation.Passes.(stubWorkflowScanLedger)},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := (&WorkflowObligation{Reads: tc.ledger, Passes: tc.ledger}).ExplainFullPass(context.Background(), tc.run, tc.params)
			testutil.FailErr(t, "explain full pass", err)
			if got != nil {
				t.Fatalf("pass = %+v, want none", got)
			}
		})
	}
}

func TestResultsAvailableAcceptsNormalPartialCoverage(t *testing.T) {
	for _, tc := range []struct {
		gate   string
		status api.CodeScanStatus
		want   string
	}{
		{"results_available", api.CodeScanStatusComplete, api.ObligationStatusComplete},
		{"complete", api.CodeScanStatusComplete, api.ObligationStatusFailed},
		{"results_available", api.CodeScanStatusFailed, api.ObligationStatusFailed},
		{"results_available", api.CodeScanStatusRunning, api.ObligationStatusPending},
	} {
		t.Run(tc.gate+string(tc.status), func(t *testing.T) {
			scan := api.CodeScan{ID: "scan", ScannerID: "sast", Status: tc.status, CoverageStatus: api.ScanCoveragePartial}
			obligation := &WorkflowObligation{Reads: stubWorkflowScanLedger{scans: []api.CodeScan{scan}}, Passes: stubWorkflowScanLedger{scans: []api.CodeScan{scan}}, Params: func(context.Context, string, string, string) (map[string]any, error) {
				return map[string]any{"categories": []any{"security"}, "full": true, "gate": tc.gate}, nil
			}}
			got, err := obligation.Status(t.Context(), "run", "ingest")
			testutil.FailErr(t, "read scanner obligation", err)
			if got.Status != tc.want {
				t.Fatalf("got %s, want %s", got.Status, tc.want)
			}
		})
	}
}

func TestSecurityCloseoutCheckerAndSessionGuidance(t *testing.T) {
	store := authorityTestStore(t)
	projectDir := t.TempDir()
	testdbseed.InsertSession(t, store.DB(), "sess-scan", testdbseed.DefaultProjectID)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-scan-1', ?, 'sess-scan', 'implementer', 'complete', 'p', 'b', ?)
	`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert worker job", err)

	checker := &SecurityCloseoutChecker{Store: store}
	testutil.FailErr(t, "empty session check", checker.CheckSession(t.Context(), "", projectDir))
	testutil.FailErr(t, "no landed changes", checker.CheckSession(t.Context(), "sess-scan", projectDir))
	if err := (&SecurityCloseoutChecker{}).CheckSession(t.Context(), "sess-scan", projectDir); err == nil {
		t.Fatal("nil store accepted")
	}

	sc := authorityScan("scan-sess-1", "assess-1", projectDir, "snap-1", "sast", api.ScanTargetPaths, nil)
	testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), sc, []string{"a.go"}, ""))
	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO landed_changes (id, worker_job_id, canonical_path, delegation_id, workflow_run_id, changed_paths_json, deleted_paths_json, scan_required, scan_id, created_at)
		VALUES ('lc-1', 'job-scan-1', ?, 'sess-scan', '', '["a.go"]', '[]', 1, 'scan-sess-1', ?)
	`, projectDir, now)
	testutil.FailErr(t, "insert landed change", err)

	landed, err := store.Reads.LatestRequiredLandedChangeForSession(t.Context(), "sess-scan")
	testutil.FailErr(t, "latest landed change", err)
	if landed == nil || landed.ID != "lc-1" || landed.ScanID != "scan-sess-1" {
		t.Fatalf("landed = %+v", landed)
	}
	var pending *GatePendingError
	if err := checker.CheckSession(t.Context(), "sess-scan", projectDir); !errors.As(err, &pending) || pending.ScanID != "scan-sess-1" {
		t.Fatalf("pending closeout error = %v", err)
	}

	coord := newTestCoordinator(t, store, nil)
	completeNextScan(t, store)
	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES ('sess-scan', 'scan-sess-1', ?)
	`, now)
	testutil.FailErr(t, "bind session scan", err)
	_, err = store.DB().ExecContext(t.Context(), `
		UPDATE code_scans SET guidance_json = '[{"code":"G1","file":"a.go","message":"check input","fix":"sanitize","count":2}]' WHERE id = 'scan-sess-1'
	`)
	testutil.FailErr(t, "seed scan guidance", err)

	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	provider := NewGuidanceProvider(coord, scancfg.AgentBudgetConfig{MaxHintsPerInjection: 1})
	provider.SetInjectRenderer(renderer)
	adapter := &SessionGuidanceAdapter{Provider: provider}
	base := []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}
	if got := provider.Prepend(t.Context(), "", base); len(got) != 1 {
		t.Fatalf("empty ids prepended: %d", len(got))
	}
	prepended := adapter.PrependGuidance(t.Context(), "sess-scan", base)
	if len(prepended) != 2 || prepended[0].Role != api.MessageRoleSystem {
		t.Fatalf("expected system guidance message, got %+v", prepended)
	}
	if again := adapter.PrependGuidance(t.Context(), "sess-scan", base); len(again) != 1 {
		t.Fatalf("watermark did not suppress duplicate guidance: %d", len(again))
	}
}

func TestWorkflowObligationEntryStatusUsesSelectedMemberAndIsolatesMismatchedPhase(t *testing.T) {
	ctx := t.Context()
	// Superseded predecessor failed, but the selected replacement member succeeded.
	// Entry-scoped fullStatus must read the single-snapshot selected member rather
	// than re-querying PassScans (which includes the failed predecessor).
	failedPredecessor := api.CodeScan{
		ID: "scan-old-failed", ScannerID: "lycaon-sast", Status: api.CodeScanStatusSuperseded,
		Error: "superseded",
	}
	replacement := api.CodeScan{
		ID: "scan-new-complete", ScannerID: "lycaon-sast", Status: api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete, FindingsCount: 2,
	}
	pass := FullPass{
		ID: "pass-entry-3",
		Members: []FullPassMember{{
			ScannerID: "lycaon-sast",
			Phase:     api.FullPassMemberStarted,
			Scan:      &replacement,
		}},
	}
	ledger := stubWorkflowScanLedger{
		// PassScans / ListByWorkflowRunID would return BOTH the failed predecessor and the replacement.
		scans:  []api.CodeScan{replacement, failedPredecessor},
		passes: []FullPass{pass},
	}

	ob := &WorkflowObligation{
		Reads:  ledger,
		Passes: ledger,
		Params: func(context.Context, string, string, string) (map[string]any, error) {
			return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
		},
		EntryID: func(_ context.Context, _, phase string) (int64, bool, error) {
			if phase == "ingest" {
				return 3, false, nil
			}
			// Mismatched phase: not legacy, no matching entry.
			return 0, false, nil
		},
	}

	got, err := ob.Status(ctx, "run-1", "ingest")
	testutil.FailErr(t, "entry-scoped status", err)
	if got.Status != api.ObligationStatusComplete {
		t.Fatalf("replacement scan status = %+v, want complete", got)
	}
	scanIDs, _ := got.Detail["scan_ids"].([]string)
	if len(scanIDs) != 1 || scanIDs[0] != replacement.ID {
		t.Fatalf("entry-scoped receipt scan_ids = %v, want only [%s]", scanIDs, replacement.ID)
	}

	// Mismatched phase must return empty rather than falling through to legacy run-wide results.
	mismatched, err := ob.Status(ctx, "run-1", "other_phase")
	testutil.FailErr(t, "mismatched phase status", err)
	if mismatched.Status != api.ObligationStatusEmpty {
		t.Fatalf("mismatched phase status = %+v, want empty", mismatched)
	}
}
