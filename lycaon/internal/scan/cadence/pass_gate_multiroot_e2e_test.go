package cadence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// multiRootFixture holds two projects over one shared folder: proj-1 covers it
// and an app folder, proj-2 covers it alone. sess-a reads both proj-1 roots,
// sess-b only the shared one, and sess-p2 only proj-2's.
type multiRootFixture struct {
	svc                 *Service
	store               *scanbase.SQLStore
	database            *db.Store
	clock               *testClock
	path                string
	dirShared, dirApp   string
	pathShared, pathApp string
}

func newMultiRootFixture(t *testing.T) *multiRootFixture {
	t.Helper()
	f := &multiRootFixture{
		clock:     newTestClock(),
		path:      filepath.Join(t.TempDir(), "multiroot-gate.db"),
		dirShared: t.TempDir(),
		dirApp:    t.TempDir(),
	}
	seedNonEmptyProject(t, f.dirShared)
	seedNonEmptyProject(t, f.dirApp)
	var err error
	f.pathShared, err = scanbase.CanonicalPath(f.dirShared)
	testutil.FailErr(t, "canonical shared", err)
	f.pathApp, err = scanbase.CanonicalPath(f.dirApp)
	testutil.FailErr(t, "canonical app", err)

	f.open(t)
	testdbseed.InsertWorkflowRun(t, f.database, "wf-p1-a", "sess-a", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, f.database, "wf-p1-b", "sess-b", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, f.database, "wf-p2", "sess-p2", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "BaselineRoot shared", f.svc.BaselineRoot(t.Context(), f.dirShared))
	testutil.FailErr(t, "BaselineRoot app", f.svc.BaselineRoot(t.Context(), f.dirApp))
	return f
}

func (f *multiRootFixture) open(t *testing.T) {
	t.Helper()
	f.database = testdbfixture.OpenPath(t, f.path)
	f.svc, f.store = newTestCadenceOn(t, f.clock, f.database)
	f.svc.RootIdentity = f.rootIdentity
	f.svc.RootVisible = func(_ context.Context, sessionID, rootID string) (bool, error) {
		switch sessionID {
		case "sess-a":
			return rootID == "root-p1-shared" || rootID == "root-p1-app", nil
		case "sess-b":
			return rootID == "root-p1-shared", nil
		case "sess-p2":
			return rootID == "root-p2-shared", nil
		default:
			return false, nil
		}
	}
}

// restart reopens the database from disk under a new cadence service.
func (f *multiRootFixture) restart(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "close db", f.database.Close())
	f.open(t)
}

func (f *multiRootFixture) rootIdentity(_ context.Context, projectID, cp string) (scanbase.RequiredRoot, bool, error) {
	switch projectID {
	case "proj-1":
		if cp == f.pathShared {
			return scanbase.RequiredRoot{RootID: "root-p1-shared", Incarnation: "p1-v1"}, true, nil
		}
		if cp == f.pathApp {
			return scanbase.RequiredRoot{RootID: "root-p1-app", Incarnation: "p1-v1"}, true, nil
		}
	case "proj-2":
		if cp == f.pathShared {
			return scanbase.RequiredRoot{RootID: "root-p2-shared", Incarnation: "p2-v1"}, true, nil
		}
	case "":
		// Without a project the shared folder is ambiguous, so only the app folder resolves.
		if cp == f.pathApp {
			return scanbase.RequiredRoot{RootID: "root-p1-app", Incarnation: "p1-v1"}, true, nil
		}
	}
	return scanbase.RequiredRoot{}, false, nil
}

func (f *multiRootFixture) requestProjectOne(t *testing.T, runID, sessionID string) scanbase.FullPass {
	t.Helper()
	pass, err := f.svc.RequestFull(t.Context(), f.dirShared, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID:       runID,
		SessionID:           sessionID,
		ProjectID:           "proj-1",
		AdditionalRootPaths: []string{f.dirApp},
	})
	testutil.FailErr(t, "RequestFull proj-1 "+sessionID, err)
	return pass
}

func (f *multiRootFixture) requestProjectTwo(t *testing.T) scanbase.FullPass {
	t.Helper()
	pass, err := f.svc.RequestFull(t.Context(), f.dirShared, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID: "wf-p2",
		SessionID:     "sess-p2",
		ProjectID:     "proj-2",
	})
	testutil.FailErr(t, "RequestFull proj-2", err)
	return pass
}

// claimBothRoots claims the pass's scan of each proj-1 root.
func (f *multiRootFixture) claimBothRoots(t *testing.T, passID string) (app, shared *api.CodeScan) {
	t.Helper()
	for range 2 {
		claimed := f.claim(t, passID)
		if claimed.CanonicalPath == f.pathApp {
			app = claimed
		} else {
			shared = claimed
		}
	}
	if app == nil || shared == nil {
		t.Fatalf("expected scans for both roots, got app=%v shared=%v", app, shared)
	}
	return app, shared
}

func (f *multiRootFixture) claim(t *testing.T, passID string) *api.CodeScan {
	t.Helper()
	claimed, err := f.store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "ClaimNext", err)
	if claimed == nil || claimed.AssessmentID != passID {
		t.Fatalf("claimed %+v, want a scan of pass %q", claimed, passID)
	}
	return claimed
}

// settle completes a claimed scan with one finding through the cadence's terminal path.
func (f *multiRootFixture) settle(t *testing.T, scan *api.CodeScan, ruleID, path string, line int) {
	t.Helper()
	won, err := f.store.Runs.MarkComplete(t.Context(), scan, oneFinding(ruleID, path, line))
	testutil.FailErr(t, "MarkComplete "+ruleID, err)
	if !won {
		t.Fatalf("MarkComplete %s lost", ruleID)
	}
	done, err := f.store.Reads.Get(t.Context(), scan.ID)
	testutil.FailErr(t, "Get "+ruleID, err)
	f.svc.OnTerminal(t.Context(), *done)
}

func oneFinding(ruleID, path string, line int) *scanoutput.Result {
	return &scanoutput.Result{FindingsCount: 1, Findings: []api.SecurityFinding{{
		RuleID:       ruleID,
		Level:        api.FindingLevelHigh,
		Message:      "nonempty finding for " + path,
		Tool:         api.ToolDescriptor{DriverID: "lycaon-sast"},
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-" + ruleID},
		Locations:    []api.SecurityFindingLocation{{URI: path, StartLine: line}},
	}}}
}

func (f *multiRootFixture) obligation(sessionID string) *scanbase.WorkflowObligation {
	return &scanbase.WorkflowObligation{
		Reads:           f.store.Reads,
		Passes:          f.store.FullPasses,
		ReconcileProofs: f.svc.ReconcilePassRootProofs,
		Params: func(_ context.Context, _, _, _ string) (map[string]any, error) {
			return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
		},
		Runs: func(_ context.Context, runID string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: runID, SessionID: sessionID}, nil
		},
	}
}

func TestMultiRootPassIsSharedOnlyWithinItsProject(t *testing.T) {
	f := newMultiRootFixture(t)
	pass := f.requestProjectOne(t, "wf-p1-a", "sess-a")
	roots, hasFrozen, err := f.store.FullPasses.RequiredRootsForPass(t.Context(), pass.ID)
	testutil.FailErr(t, "RequiredRootsForPass proj-1", err)
	if !hasFrozen || len(roots) != 2 {
		t.Fatalf("proj-1 frozen roots = %+v (hasFrozen=%v), want 2 roots", roots, hasFrozen)
	}

	if joined := f.requestProjectOne(t, "wf-p1-b", "sess-b"); joined.ID != pass.ID {
		t.Fatalf("compatible recipient sess-b created %s instead of joining %s", joined.ID, pass.ID)
	}

	other := f.requestProjectTwo(t)
	if other.ID == pass.ID {
		t.Fatalf("overlapping proj-2 reused incompatible proj-1 pass %s", pass.ID)
	}
	otherRoots, _, err := f.store.FullPasses.RequiredRootsForPass(t.Context(), other.ID)
	testutil.FailErr(t, "RequiredRootsForPass proj-2", err)
	if len(otherRoots) != 1 || otherRoots[0].RootID != "root-p2-shared" {
		t.Fatalf("proj-2 frozen roots = %+v, want [root-p2-shared]", otherRoots)
	}

	scans, err := f.store.FullPasses.PassScans(t.Context(), pass.ID)
	testutil.FailErr(t, "PassScans proj-1", err)
	if len(scans) != 2 {
		t.Fatalf("proj-1 pass scans = %d, want 2 (one per required root)", len(scans))
	}
}

func TestProofLostToAWriteFailureIsRecoveredAfterRestart(t *testing.T) {
	f := newMultiRootFixture(t)
	pass := f.requestProjectOne(t, "wf-p1-a", "sess-a")
	f.requestProjectOne(t, "wf-p1-b", "sess-b")

	// The additional root settles first, and its proof fails to store.
	appScan, sharedScan := f.claimBothRoots(t, pass.ID)
	f.svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
		if proof.RootID == "root-p1-app" {
			return errors.New("transient sqlite busy")
		}
		return nil
	}
	f.settle(t, appScan, "sast.app", "main.go", 10)
	f.svc.ProofPersistHook = nil
	f.settle(t, sharedScan, "sast.shared", "main.go", 20)
	f.restart(t)

	unreconciled := f.obligation("sess-a")
	unreconciled.ReconcileProofs = nil
	before, err := unreconciled.Status(t.Context(), "wf-p1-a", "verify")
	testutil.FailErr(t, "Status before recovery", err)
	if before.Status != api.ObligationStatusFailed {
		t.Fatalf("status before proof recovery = %q (err=%q), want failed", before.Status, before.Error)
	}

	afterA, err := f.obligation("sess-a").Status(t.Context(), "wf-p1-a", "verify")
	testutil.FailErr(t, "Status sess-a after recovery", err)
	if afterA.Status != api.ObligationStatusComplete {
		t.Fatalf("sess-a status after recovery = %q (err=%q), want complete", afterA.Status, afterA.Error)
	}

	// sess-a's complete proofs in the same pass never answer for sess-b.
	afterB, err := f.obligation("sess-b").Status(t.Context(), "wf-p1-b", "verify")
	testutil.FailErr(t, "Status sess-b after recovery", err)
	if afterB.Status != api.ObligationStatusFailed || !strings.Contains(afterB.Error, "withheld_scope") {
		t.Fatalf("sess-b status = %q (err=%q), want failed withheld_scope", afterB.Status, afterB.Error)
	}

	f.requireTotalsCarryDurableProof(t, pass.ID)
}

// requireTotalsCarryDurableProof compares the proof digest SQL reports for the
// app root with the one stored for sess-a.
func (f *multiRootFixture) requireTotalsCarryDurableProof(t *testing.T, passID string) {
	t.Helper()
	audience := scanbase.SessionProofAudience("sess-a")
	readers := &recordrelations.Readers{}
	(&scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}).BindRoot(readers, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-1",
		RootID:          "root-p1-app",
		RootIncarnation: "p1-v1",
		CanonicalPath:   f.pathApp,
		Audience:        audience,
	}, "sess-a")
	totals, _, err := readers.ScanTotalsForPass(t.Context(), recordrelations.Request{
		Equal: map[string]any{"pass_id": passID},
	})
	testutil.FailErr(t, "ScanTotalsForPass", err)
	if len(totals) == 0 {
		t.Fatal("ScanTotalsForPass returned no rows for root-p1-app")
	}
	stored, err := f.store.FullPasses.ListPassRootProofs(t.Context(), passID)
	testutil.FailErr(t, "ListPassRootProofs", err)
	var durable string
	for _, proof := range stored {
		if proof.RootID == "root-p1-app" && proof.Audience == audience {
			durable = proof.ProofDigest
			break
		}
	}
	if durable == "" || totals[0].ProofDigest != durable {
		t.Fatalf("SQL proof_digest %q != durable ProofDigest %q", totals[0].ProofDigest, durable)
	}
}

func TestOverlappingProjectNeedsItsOwnScanOfTheSharedRoot(t *testing.T) {
	f := newMultiRootFixture(t)
	passOne := f.requestProjectOne(t, "wf-p1-a", "sess-a")
	passTwo := f.requestProjectTwo(t)
	appScan, sharedScan := f.claimBothRoots(t, passOne.ID)
	f.settle(t, appScan, "sast.app", "main.go", 10)
	f.settle(t, sharedScan, "sast.shared", "main.go", 20)
	f.restart(t)

	before, err := f.obligation("sess-p2").Status(t.Context(), "wf-p2", "verify")
	testutil.FailErr(t, "Status proj-2 before own scan", err)
	if before.Status == api.ObligationStatusComplete {
		t.Fatal("proj-2 workflow completed using proj-1's scan of the shared path")
	}

	// A changed source needs a new snapshot, so proj-2 cannot reuse proj-1's scan.
	testutil.FailErr(t, "change the shared folder", os.WriteFile(filepath.Join(f.dirShared, "proj2.go"), []byte("package main\nfunc proj2() {}\n"), 0o644))
	f.svc.Tick(t.Context())
	f.settle(t, f.claim(t, passTwo.ID), "sast.p2", "proj2.go", 2)

	after, err := f.obligation("sess-p2").Status(t.Context(), "wf-p2", "verify")
	testutil.FailErr(t, "Status proj-2 after own scan", err)
	if after.Status != api.ObligationStatusComplete {
		t.Fatalf("proj-2 status after own scan = %q (err=%q), want complete", after.Status, after.Error)
	}
}

func TestPassWithoutASessionOrWorkflowSettlesComplete(t *testing.T) {
	f := newMultiRootFixture(t)
	pass, err := f.svc.RequestFull(t.Context(), f.dirApp, []string{"lycaon-sast"}, api.ScanTriggerManual, scanbase.FullScanContext{
		ProjectID: "proj-1",
	})
	testutil.FailErr(t, "RequestFull unbound", err)
	f.settle(t, f.claim(t, pass.ID), "sast.unbound", "main.go", 1)

	view, err := f.store.FullPasses.OpenReadView(t.Context())
	testutil.FailErr(t, "open read view", err)
	defer view.Close()
	passes, err := view.PassesForScope(t.Context(), "proj-1", "root-p1-app", "", f.dirApp)
	testutil.FailErr(t, "list the folder's passes", err)
	found := false
	for _, p := range passes {
		if p.Pass.PassID == pass.ID {
			if p.Pass.State != "settled" || !p.Pass.Complete {
				t.Fatalf("unbound pass = %+v, want state=settled complete=true", p.Pass)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("unbound pass %s is missing from its folder", pass.ID)
	}
}

const dispatchedPassID = "pass-dispatch-bound"

// dispatchedPassFixture holds a two-root pass whose primary root has an
// assessment and whose app root has no dispatched snapshot yet.
type dispatchedPassFixture struct {
	store    *scanbase.SQLStore
	database *db.Store
	pathApp  string
}

func newDispatchedPassFixture(t *testing.T) *dispatchedPassFixture {
	t.Helper()
	database := testdbfixture.Open(t, "dispatched-pass.db")
	f := &dispatchedPassFixture{store: scanbase.NewSQLStore(database), database: database, pathApp: canonicalTempDir(t)}
	pathShared := canonicalTempDir(t)
	testutil.FailErr(t, "insert two-root pass", f.store.FullPasses.InsertFullPass(t.Context(), scanbase.FullPassDraft{
		ID:            dispatchedPassID,
		CanonicalPath: pathShared,
		Scanners:      []string{"lycaon-sast"},
		Trigger:       api.ScanTriggerPhaseEnter,
		RequestedAt:   newTestClock().Now(),
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: "root-p1-shared", Incarnation: "p1-v1", ProjectID: "proj-1", CanonicalPath: pathShared},
			{RootID: "root-p1-app", Incarnation: "p1-v1", ProjectID: "proj-1", CanonicalPath: f.pathApp},
		},
	}))
	_, err := f.store.Runs.EnsureAssessment(t.Context(), scanbase.AssessmentDraft{
		ID:               dispatchedPassID,
		CanonicalPath:    pathShared,
		SourceSnapshotID: "snap-shared-live",
		RequiredScanners: []string{"lycaon-sast"},
		Target:           scanbase.TargetSelection{Kind: api.ScanTargetFull},
		Trigger:          api.ScanTriggerPhaseEnter,
	})
	testutil.FailErr(t, "EnsureAssessment primary", err)
	return f
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	path, err := scanbase.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "canonical path", err)
	return path
}

func (f *dispatchedPassFixture) bindApp(t *testing.T, snapshotID string) {
	t.Helper()
	testutil.FailErr(t, "BindPassRootSnapshot", f.store.FullPasses.BindPassRootSnapshot(t.Context(), dispatchedPassID, f.pathApp, snapshotID))
}

// pointSeriesAt makes a root's scan series work for passID.
func (f *dispatchedPassFixture) pointSeriesAt(t *testing.T, canonical, desiredPassID, dispatchPassID string) {
	t.Helper()
	testutil.FailErr(t, "UpsertSeries", f.store.Series.UpsertSeries(t.Context(), scanbase.SeriesRow{
		CanonicalPath:  canonical,
		ScannerID:      "lycaon-sast",
		Categories:     []api.ScanCategory{api.ScanCategorySAST},
		DesiredPassID:  desiredPassID,
		DispatchPassID: dispatchPassID,
	}))
}

func (f *dispatchedPassFixture) insertScan(t *testing.T, canonical, snapshotID string) error {
	t.Helper()
	return f.store.Runs.Insert(t.Context(), api.CodeScan{
		ScanSource:    api.ScanSource{SourceSnapshotID: snapshotID},
		CanonicalPath: canonical,
		ScannerID:     "lycaon-sast",
		AssessmentID:  dispatchedPassID,
		TargetKind:    api.ScanTargetFull,
		Status:        api.CodeScanStatusPending,
	}, nil, "")
}

func TestPassRefusesARootOutsideItsFrozenMembership(t *testing.T) {
	f := newDispatchedPassFixture(t)
	foreign := canonicalTempDir(t)
	f.pointSeriesAt(t, foreign, dispatchedPassID, dispatchedPassID)
	if err := f.store.FullPasses.BindPassRootSnapshot(t.Context(), dispatchedPassID, foreign, "snap-foreign"); err == nil {
		t.Fatal("BindPassRootSnapshot accepted a series outside the frozen pass membership")
	}
	if err := f.insertScan(t, foreign, "snap-foreign"); err == nil {
		t.Fatal("a scan outside the frozen pass membership was accepted")
	}
}

func TestAdditionalRootScanMustUseTheDispatchedSnapshot(t *testing.T) {
	f := newDispatchedPassFixture(t)
	f.pointSeriesAt(t, f.pathApp, dispatchedPassID, dispatchedPassID)
	if err := f.insertScan(t, f.pathApp, "snap-app-unbound"); err == nil {
		t.Fatal("a scan was accepted before dispatch bound its snapshot")
	}
	f.bindApp(t, "snap-app-live")
	if err := f.insertScan(t, f.pathApp, "snap-app-stale"); err == nil {
		t.Fatal("a stale first result was accepted")
	}

	// The binding belongs to the pass, so a retry survives its series moving on.
	f.pointSeriesAt(t, f.pathApp, "other-newer-pass", "")
	testutil.FailErr(t, "retry after series rotation", f.insertScan(t, f.pathApp, "snap-app-live"))
	claimed, err := f.store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim retry scan", err)
	if claimed.AssessmentID != dispatchedPassID {
		t.Fatalf("claimed %q, want %q", claimed.AssessmentID, dispatchedPassID)
	}
	_, err = f.store.Runs.MarkComplete(t.Context(), claimed, oneFinding("sast.retry", "main.go", 1))
	testutil.FailErr(t, "complete retry scan", err)
}

func TestScanOfAPassWithUnreadableRootsReportsTheCorruption(t *testing.T) {
	f := newDispatchedPassFixture(t)
	f.bindApp(t, "snap-app-live")
	var frozen string
	testutil.FailErr(t, "read frozen roots", f.database.QueryRowContext(t.Context(),
		`SELECT required_roots_json FROM security_full_passes WHERE id = ?`, dispatchedPassID).Scan(&frozen))
	setFrozen := func(value string) {
		t.Helper()
		_, err := f.database.ExecContext(t.Context(), `UPDATE security_full_passes SET required_roots_json = ? WHERE id = ?`, value, dispatchedPassID)
		testutil.FailErr(t, "write frozen roots", err)
	}
	setFrozen(`{"not":"an-array"}`)
	if err := f.insertScan(t, f.pathApp, "snap-app-live"); !errors.Is(err, scanbase.ErrCorruptPassRoots) {
		t.Fatalf("scan of a pass with unreadable roots: err = %v, want ErrCorruptPassRoots", err)
	}
	setFrozen(frozen)
	testutil.FailErr(t, "same scan once the roots are readable", f.insertScan(t, f.pathApp, "snap-app-live"))
}

func allPaths(context.Context) (scanfindings.PathScope, error) {
	return scanfindings.PathScope{}, nil
}
