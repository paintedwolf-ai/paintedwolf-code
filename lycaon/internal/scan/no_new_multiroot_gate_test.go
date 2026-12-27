package scan

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedMultirootFullPassForNoNewGate(t *testing.T, store *SQLStore, runID, sessionID, projectID string, roots []RequiredRoot, startedAt time.Time) string {
	t.Helper()
	ctx := t.Context()
	testdbseed.InsertWorkflowRun(t, store.DB(), runID, sessionID, projectID)
	passID := "pass-no-new-multiroot"
	testutil.FailErr(t, "insert full pass", store.FullPasses.InsertFullPass(ctx, FullPassDraft{
		ID:            passID,
		CanonicalPath: roots[0].CanonicalPath,
		Trigger:       api.ScanTriggerPhaseEnter,
		Scanners:      []string{"sast"},
		RequestedAt:   startedAt,
		StartOrder:    1,
		RequiredRoots: roots,
	}))
	testutil.FailErr(t, "bind requester", store.FullPasses.BindFullPassRequester(ctx, passID, FullScanContext{
		WorkflowRunID: runID,
		SessionID:     sessionID,
		ProjectID:     projectID,
	}))
	testutil.FailErr(t, "mark started", store.FullPasses.MarkFullPassStarted(ctx, passID, startedAt))

	audiences := []string{PassCompletionAudience, SessionProofAudience(sessionID)}
	for i, root := range roots {
		scanID := "scan-" + root.RootID
		snapID := "snap-" + root.RootID
		assessmentID := passID
		if i > 0 {
			assessmentID = "assessment-" + root.RootID
		}
		sc := authorityScan(scanID, assessmentID, root.CanonicalPath, snapID, "sast", api.ScanTargetFull, nil)
		sc.WorkflowRunID = runID
		sc.SessionID = sessionID
		testutil.FailErr(t, "insert scan "+root.RootID, store.Runs.Insert(ctx, sc, nil, ""))
		completed := completeNextScan(t, store)
		_, err := store.DB().ExecContext(ctx,
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`,
			passID, completed.ID, timelayout.Format(startedAt.UTC()),
		)
		testutil.FailErr(t, "bind assessment scan "+root.RootID, err)
		testutil.FailErr(t, "bind pass scan "+root.RootID, store.FullPasses.BindFullPassScan(ctx, passID, completed.ID))
		ans, err := AnswerRequiredRoot(passID, root, []string{"sast"}, []api.CodeScan{completed})
		testutil.FailErr(t, "answer root "+root.RootID, err)
		for _, audience := range audiences {
			proof := PassProof{
				Operation:         "scan_totals_for_pass",
				ResultDigest:      ans.ResultDigest,
				Audience:          audience,
				PassID:            passID,
				RootID:            root.RootID,
				RootIncarnation:   root.Incarnation,
				InventoryRevision: ans.InventoryRevision,
				ScopeComplete:     true,
			}
			proof.Digest = ComputeProofDigest(proof)
			testutil.FailErr(t, "record proof "+root.RootID, store.FullPasses.RecordPassRootProof(ctx, PassRootProof{
				PassID:            passID,
				RootID:            root.RootID,
				Incarnation:       root.Incarnation,
				Operation:         proof.Operation,
				Audience:          audience,
				ResultDigest:      proof.ResultDigest,
				InventoryRevision: proof.InventoryRevision,
				ProofDigest:       proof.Digest,
				Complete:          true,
				RecordedAt:        timelayout.Format(startedAt.Add(time.Duration(i+1) * time.Second).UTC()),
			}))
		}
	}
	return passID
}

func TestWorkflowNoNewGateCoversEveryFrozenFolder(t *testing.T) {
	runStarted := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name           string
		introduceIn    string
		corruptIn      string
		wantStatus     string
		wantIntroduced int
		wantErr        bool
	}{
		{name: "finding in first folder fails gate", introduceIn: "first", wantStatus: api.ObligationStatusFailed, wantIntroduced: 1},
		{name: "finding in second folder fails gate", introduceIn: "second", wantStatus: api.ObligationStatusFailed, wantIntroduced: 1},
		{name: "clean in both folders passes gate", wantStatus: api.ObligationStatusComplete, wantIntroduced: 0},
		{name: "undecodable finding in second folder does not pass", corruptIn: "second", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := authorityTestStore(t)
			ctx := t.Context()
			dirA, err := CanonicalPath(t.TempDir())
			testutil.FailErr(t, "canonical dirA", err)
			dirB, err := CanonicalPath(t.TempDir())
			testutil.FailErr(t, "canonical dirB", err)
			roots := []RequiredRoot{
				{RootID: "root-a", Incarnation: "inc-a", ProjectID: "proj-1", CanonicalPath: dirA, Scanners: []string{"sast"}},
				{RootID: "root-b", Incarnation: "inc-b", ProjectID: "proj-1", CanonicalPath: dirB, Scanners: []string{"sast"}},
			}
			seedMultirootFullPassForNoNewGate(t, store, "run-1", "sess-1", "proj-1", roots, runStarted)

			targetPath := dirA
			targetScanID := "scan-root-a"
			targetSnapID := "snap-root-a"
			if tc.introduceIn == "second" || tc.corruptIn == "second" {
				targetPath = dirB
				targetScanID = "scan-root-b"
				targetSnapID = "snap-root-b"
			}
			if tc.introduceIn != "" {
				sc := &api.CodeScan{
					ID:               targetScanID,
					CanonicalPath:    targetPath,
					ScannerID:        "sast",
					SourceSnapshotID: targetSnapID,
				}
				finding := findingstest.Finding("rule-high", api.FindingLevelHigh, "introduced high", "a.go", 10)
				testutil.FailErr(t, "record introduced finding", store.Findings.RecordFindingEvents(ctx, sc, []api.SecurityFinding{finding}, nil, runStarted.Add(time.Second)))
			}
			if tc.corruptIn != "" {
				_, err := store.DB().ExecContext(ctx, `
					INSERT INTO scan_finding_events (
						canonical_path, scanner_id, fingerprint, event, snapshot_id, scan_id, observed_at, finding_json
					) VALUES (?, 'sast', 'fp-corrupt', 'introduced', ?, ?, ?, '{"level":123}')
				`, targetPath, targetSnapID, targetScanID, timelayout.Format(runStarted.Add(time.Second).UTC()))
				testutil.FailErr(t, "insert corrupt finding event", err)
			}

			obligation := &WorkflowObligation{
				Reads:   store.Reads,
				Passes:  store.FullPasses,
				History: store.Findings,
				Params: func(context.Context, string, string, string) (map[string]any, error) {
					return map[string]any{"categories": []any{"security"}, "full": true, "gate": "no_new"}, nil
				},
				Runs: func(context.Context, string) (*api.WorkflowRun, error) {
					return &api.WorkflowRun{ID: "run-1", SessionID: "sess-1", ProjectID: "proj-1", CreatedAt: runStarted}, nil
				},
				// Full runs must use the frozen pass roots rather than deriving folders from Projects/ProjectRoots.
				Projects: func(context.Context, string) (string, error) {
					t.Fatal("Projects lookup must not be called when full pass provides frozen roots")
					return "", nil
				},
				ProjectRoots: func(context.Context, string) ([]string, error) {
					t.Fatal("ProjectRoots lookup must not be called when full pass provides frozen roots")
					return nil, nil
				},
			}

			got, err := obligation.Status(ctx, "run-1", "verify")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Status = %+v, want error for undecodable finding", got)
				}
				return
			}
			testutil.FailErr(t, "obligation.Status", err)
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %q (error=%q), want %q (detail=%+v)", got.Status, got.Error, tc.wantStatus, got.Detail)
			}
			if got.Detail["introduced_since_run"] != tc.wantIntroduced {
				t.Fatalf("introduced_since_run = %v, want %d", got.Detail["introduced_since_run"], tc.wantIntroduced)
			}
		})
	}
}

func TestWorkflowNoNewGateWithoutFullCoversAllProjectFolders(t *testing.T) {
	runStarted := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name           string
		introduceIn    string
		corruptIn      string
		wantStatus     string
		wantIntroduced int
		wantErr        bool
	}{
		{name: "finding in first folder fails gate", introduceIn: "first", wantStatus: api.ObligationStatusFailed, wantIntroduced: 1},
		{name: "finding in second folder fails gate", introduceIn: "second", wantStatus: api.ObligationStatusFailed, wantIntroduced: 1},
		{name: "undecodable finding in second folder does not pass", corruptIn: "second", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := authorityTestStore(t)
			ctx := t.Context()
			dirA, err := CanonicalPath(t.TempDir())
			testutil.FailErr(t, "canonical dirA", err)
			dirB, err := CanonicalPath(t.TempDir())
			testutil.FailErr(t, "canonical dirB", err)

			targetPath := dirA
			if tc.introduceIn == "second" || tc.corruptIn == "second" {
				targetPath = dirB
			}
			if tc.introduceIn != "" {
				finding := findingstest.Finding("rule-high", api.FindingLevelHigh, "delta high", "b.go", 4)
				sc := authorityScan("delta-scan-1", "delta-assessment-1", targetPath, "delta-snap-1", "sast", api.ScanTargetPaths, nil)
				testutil.FailErr(t, "insert delta scan", store.Runs.Insert(ctx, sc, []string{"b.go"}, ""))
				completed := completeNextScan(t, store, finding)
				testutil.FailErr(t, "record introduced finding", store.Findings.RecordFindingEvents(ctx, &completed, []api.SecurityFinding{finding}, nil, runStarted.Add(time.Second)))
			}
			if tc.corruptIn != "" {
				_, err := store.DB().ExecContext(ctx, `
					INSERT INTO scan_finding_events (
						canonical_path, scanner_id, fingerprint, event, snapshot_id, scan_id, observed_at, finding_json
					) VALUES (?, 'sast', 'fp-corrupt', 'introduced', 'delta-snap-1', 'delta-scan-1', ?, '{"level":123}')
				`, targetPath, timelayout.Format(runStarted.Add(time.Second).UTC()))
				testutil.FailErr(t, "insert corrupt finding event", err)
			}

			obligation := &WorkflowObligation{
				Reads:   store.Reads,
				Passes:  store.FullPasses,
				History: store.Findings,
				Params: func(context.Context, string, string, string) (map[string]any, error) {
					return map[string]any{"categories": []any{"security"}, "full": false, "gate": "no_new"}, nil
				},
				Runs: func(context.Context, string) (*api.WorkflowRun, error) {
					return &api.WorkflowRun{ID: "run-1", SessionID: "sess-1", ProjectID: "proj-1", CreatedAt: runStarted}, nil
				},
				Projects: func(context.Context, string) (string, error) { return dirA, nil },
				ProjectRoots: func(context.Context, string) ([]string, error) {
					return []string{dirA, dirB}, nil
				},
			}

			got, err := obligation.Status(ctx, "run-1", "implement")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Status = %+v, want error for undecodable finding", got)
				}
				return
			}
			testutil.FailErr(t, "obligation.Status", err)
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %q (error=%q), want %q", got.Status, got.Error, tc.wantStatus)
			}
			if got.Detail["introduced_since_run"] != tc.wantIntroduced {
				t.Fatalf("introduced_since_run = %v, want %d", got.Detail["introduced_since_run"], tc.wantIntroduced)
			}
		})
	}
}
