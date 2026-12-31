package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// scanPassApp is a built application with two projects over one shared folder.
// Coordinator sessA sees both proj1 roots, its child sessB only the shared one,
// and sessP2 runs in proj2. Every session's workflow run requested a full pass,
// and only proj1's scans have finished.
type scanPassApp struct {
	app          *ServeApp
	projects     *project.SQLRegistry
	obligation   *scanbase.WorkflowObligation
	cadence      *scancadence.Service
	scans        *scanbase.SQLStore
	proj1, proj2 *project.Project
	sessA, sessB *wire.Session
	// The two proj1 roots.
	sharedRootID, appRootID string
	dirShared, dirApp       string
	pass1                   string
}

func newScanPassApp(t *testing.T, shared repochange.SettleStatus) *scanPassApp {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })

	f := &scanPassApp{app: app, dirShared: t.TempDir(), dirApp: t.TempDir()}
	store, ok := app.DB.(*db.Store)
	if !ok {
		t.Fatalf("app.DB = %T, want *db.Store", app.DB)
	}
	f.scans = scanbase.NewSQLStore(store)
	if f.projects, ok = app.projects.(*project.SQLRegistry); !ok {
		t.Fatalf("app.projects = %T, want *project.SQLRegistry", app.projects)
	}
	if f.obligation, ok = app.Workflows.Manager.Obligations.Kinds[scanbase.WorkflowObligationKind].(*scanbase.WorkflowObligation); !ok {
		t.Fatal("the application registered no scan obligation")
	}
	if f.cadence, ok = f.obligation.Full.(*scancadence.Service); !ok {
		t.Fatalf("obligation.Full = %T, want *cadence.Service", f.obligation.Full)
	}
	// The scanner returns fixture findings for each real capture.
	registry := &scantest.MockRegistry{Scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-sast", CategoryList: []wire.ScanCategory{wire.ScanCategorySAST, wire.ScanCategorySecurity}},
	}}
	f.cadence.Registry = registry
	f.obligation.Triggers.Registry = registry
	registerScanPassManifest(app)

	f.createProjects(t, shared)
	f.requestPasses(t, store)
	f.finishProjectOneScans(t, shared)
	return f
}

func registerScanPassManifest(app *ServeApp) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "test-workflow",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "verify",
				OnEnter: workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{
					Kind: scanbase.WorkflowObligationKind, Params: fullPassParams(),
				}}},
				Next: "done",
			},
			{ID: "done", Terminal: true},
		},
	})
	app.Workflows.Manager.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"test-workflow@1.0.0": manifest,
	})
}

func fullPassParams() map[string]any {
	return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}
}

func (f *scanPassApp) createProjects(t *testing.T, shared repochange.SettleStatus) {
	t.Helper()
	testutil.FailErr(t, "seed shared", os.WriteFile(filepath.Join(f.dirShared, "shared.go"), []byte("package shared\n"), 0o644))
	testutil.FailErr(t, "seed app", os.WriteFile(filepath.Join(f.dirApp, "app.go"), []byte("package app\n"), 0o644))
	// The fixture files never change. Establish both watches before
	// attachment so delivery evidence is independent of kernel scheduling.
	repochangetest.ControlStream(t, f.dirShared, shared)
	repochangetest.ControlStream(t, f.dirApp, repochange.SettleQuiet)
	repochangetest.Watch(t, f.dirShared)
	repochangetest.Watch(t, f.dirApp)
	sharedRoot := []project.AttachRootParams{{Path: f.dirShared, Label: "shared"}}
	created, err := f.projects.Create(t.Context(), project.CreateParams{Name: "proj-one", Roots: sharedRoot})
	testutil.FailErr(t, "create proj1", err)
	_, err = f.projects.AttachRoot(t.Context(), created.ID, project.AttachRootParams{Path: f.dirApp, Label: "app"})
	testutil.FailErr(t, "attach dirApp to proj1", err)
	f.proj1, err = f.projects.Get(t.Context(), created.ID)
	testutil.FailErr(t, "reload proj1", err)
	if len(f.proj1.Roots) != 2 {
		t.Fatalf("proj1 roots = %d, want 2", len(f.proj1.Roots))
	}
	f.sharedRootID, f.appRootID = f.proj1.Roots[0].ID, f.proj1.Roots[1].ID

	f.proj2, err = f.projects.Create(t.Context(), project.CreateParams{Name: "proj-two", Roots: sharedRoot})
	testutil.FailErr(t, "create proj2", err)
	if len(f.proj2.Roots) != 1 {
		t.Fatalf("proj2 roots = %d, want 1", len(f.proj2.Roots))
	}
}

// requestPasses enters a scan phase in a workflow run of each session.
func (f *scanPassApp) requestPasses(t *testing.T, store *db.Store) {
	t.Helper()
	repo := sessionstore.NewSQL(f.app.DB).Sessions
	var err error
	f.sessA, err = repo.Create(t.Context(), wire.CreateSessionRequest{ProjectID: f.proj1.ID, Posture: wire.SessionPostureBuild}, f.proj1.ID)
	testutil.FailErr(t, "create sessA", err)
	f.sessB, err = repo.CreateChild(t.Context(), f.sessA, wire.SpawnChildRequest{
		AgentType: "implementer",
		Prompt:    "scoped to shared root",
	})
	testutil.FailErr(t, "create sessB", err)
	_, err = store.ExecContext(t.Context(), `UPDATE sessions SET workspace_root_id = ? WHERE id = ?`, f.sharedRootID, f.sessB.ID)
	testutil.FailErr(t, "pin sessB workspace_root_id", err)
	sessP2, err := repo.Create(t.Context(), wire.CreateSessionRequest{ProjectID: f.proj2.ID, Posture: wire.SessionPostureBuild}, f.proj2.ID)
	testutil.FailErr(t, "create sessP2", err)

	runs := []*wire.WorkflowRun{
		{ID: "wf-app-p1-a", SessionID: f.sessA.ID, ProjectID: f.proj1.ID},
		{ID: "wf-app-p1-b", SessionID: f.sessB.ID, ProjectID: f.proj1.ID},
		{ID: "wf-app-p2", SessionID: sessP2.ID, ProjectID: f.proj2.ID},
	}
	for _, run := range runs {
		testdbseed.InsertWorkflowRun(t, store, run.ID, run.SessionID, run.ProjectID)
		_, err := store.ExecContext(t.Context(), `UPDATE workflow_runs SET current_phase = 'verify' WHERE id = ?`, run.ID)
		testutil.FailErr(t, "set verify phase "+run.ID, err)
		run.CurrentPhase = "verify"
		run.Revision = 1
		vars := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
			EntryID: 1, Kind: runstate.PhaseWakeEntry, Phase: "verify",
		})
		testutil.FailErr(t, "stamp entry 1 "+run.ID, f.app.Workflows.Store.State.UpdateVars(t.Context(), run, f.dirShared, vars))
	}
	for _, run := range runs {
		testutil.FailErr(t, "OnPhaseEnter "+run.ID, f.obligation.OnPhaseEnter(t.Context(), run, 1, f.dirShared, fullPassParams()))
	}

	passes1, err := f.scans.FullPasses.ListPassesWithScansForProject(t.Context(), f.proj1.ID, scanbase.PassStatusOptions{})
	testutil.FailErr(t, "ListPassesWithScansForProject proj1", err)
	if len(passes1) != 1 || len(passes1[0].Pass.RequiredRoots) != 2 {
		t.Fatalf("proj1 passes = %+v, want 1 pass with 2 frozen roots", passes1)
	}
	passes2, err := f.scans.FullPasses.ListPassesWithScansForProject(t.Context(), f.proj2.ID, scanbase.PassStatusOptions{})
	testutil.FailErr(t, "ListPassesWithScansForProject proj2", err)
	if len(passes2) != 1 || len(passes2[0].Pass.RequiredRoots) != 1 || passes2[0].Pass.PassID == passes1[0].Pass.PassID {
		t.Fatalf("proj2 passes = %+v, want 1 distinct pass with 1 frozen root", passes2)
	}
	f.pass1 = passes1[0].Pass.PassID
}

// finishProjectOneScans completes the scan of each proj1 root. No profile may
// read recovery files, so the coordinator cannot see the app root's second finding.
func (f *scanPassApp) finishProjectOneScans(t *testing.T, shared repochange.SettleStatus) {
	t.Helper()
	for range 2 {
		claimed, err := f.scans.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "ClaimNext proj1", err)
		if claimed.AssessmentID != f.pass1 {
			t.Fatalf("claimed %q, want proj1 pass %q", claimed.AssessmentID, f.pass1)
		}
		files := []string{"file.go"}
		if claimed.CanonicalPath == scanRootPath(f.dirApp) {
			files = append(files, settingsoverlay.RecoveryRelPath+"/kept.go")
		}
		result := &scanoutput.Result{FindingsCount: len(files)}
		for _, file := range files {
			result.Findings = append(result.Findings, findingstest.Finding("sast.app.e2e", wire.FindingLevelHigh, "finding in "+file, file, 1))
		}
		won, err := f.scans.Runs.MarkComplete(t.Context(), claimed, result)
		testutil.FailErr(t, "MarkComplete proj1", err)
		if !won {
			t.Fatal("MarkComplete proj1 lost")
		}
		done, err := f.scans.Reads.Get(t.Context(), claimed.ID)
		testutil.FailErr(t, "Get proj1 done", err)
		quality, coverage := sourcesnapshot.CaptureExact, wire.ScanCoverageComplete
		if claimed.CanonicalPath == scanRootPath(f.dirShared) && shared == repochange.SettleUnsettled {
			quality, coverage = sourcesnapshot.CaptureObserved, wire.ScanCoveragePartial
		}
		if claimed.SourceSnapshotID == "" || done.SourceSnapshotID != claimed.SourceSnapshotID ||
			claimed.SourceCaptureQuality != string(quality) || done.SourceCaptureQuality != string(quality) ||
			claimed.SourceAdmissionMode != string(sourcesnapshot.AdmissionScope) || done.SourceAdmissionMode != claimed.SourceAdmissionMode ||
			done.CoverageStatus != coverage {
			t.Fatalf("scan %s from %s (%s, %s) finished on %s (%s, %s) with coverage %s, want %s and %s",
				claimed.CanonicalPath, claimed.SourceSnapshotID, claimed.SourceCaptureQuality, claimed.SourceAdmissionMode,
				done.SourceSnapshotID, done.SourceCaptureQuality, done.SourceAdmissionMode, done.CoverageStatus, quality, coverage)
		}
		f.cadence.OnTerminal(t.Context(), *done)
	}
}

func (f *scanPassApp) requireStatus(t *testing.T, runID, want string) {
	t.Helper()
	got, err := f.obligation.Status(t.Context(), runID, "verify")
	testutil.FailErr(t, "Status "+runID, err)
	if got.Status != want {
		t.Fatalf("%s status = %q (err=%q), want %s", runID, got.Status, got.Error, want)
	}
}

func (f *scanPassApp) proofs(t *testing.T) []scanbase.PassRootProof {
	t.Helper()
	stored, err := f.scans.FullPasses.ListPassRootProofs(t.Context(), f.pass1)
	testutil.FailErr(t, "ListPassRootProofs proj1", err)
	return stored
}

// TestBuildWiresWorkflowRunEntryIDIntoScanObligation verifies that the real
// build_workflows.go wiring connects WorkflowRunEntryID so scan status checks
// see the workflow run's current phase visit identity and distinguish revisits.
func TestBuildWiresWorkflowRunEntryIDIntoScanObligation(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })

	store, ok := app.DB.(*db.Store)
	if !ok {
		t.Fatalf("app.DB = %T, want *db.Store", app.DB)
	}
	projects, ok := app.projects.(*project.SQLRegistry)
	if !ok {
		t.Fatalf("app.projects = %T, want *project.SQLRegistry", app.projects)
	}
	obligation, ok := app.Workflows.Manager.Obligations.Kinds[scanbase.WorkflowObligationKind].(*scanbase.WorkflowObligation)
	if !ok {
		t.Fatal("application registered no scan obligation")
	}
	if obligation.EntryID == nil {
		t.Fatal("build_workflows did not wire WorkflowObligation.EntryID")
	}
	cadence, ok := obligation.Full.(*scancadence.Service)
	if !ok {
		t.Fatalf("obligation.Full = %T, want *cadence.Service", obligation.Full)
	}
	registry := &scantest.MockRegistry{Scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-sast", CategoryList: []wire.ScanCategory{wire.ScanCategorySAST, wire.ScanCategorySecurity}},
	}}
	cadence.Registry = registry
	obligation.Triggers.Registry = registry
	registerScanPassManifest(app)

	dir := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	repochangetest.ControlStream(t, dir, repochange.SettleQuiet)
	repochangetest.Watch(t, dir)
	proj, err := projects.Create(t.Context(), project.CreateParams{
		Name:  "entry-id-wiring",
		Roots: []project.AttachRootParams{{Path: dir, Label: "root"}},
	})
	testutil.FailErr(t, "create project", err)
	sess, err := sessionstore.NewSQL(app.DB).Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create session", err)

	const runID = "wf-entry-id-wiring"
	const phase = "verify"
	testdbseed.InsertWorkflowRun(t, store, runID, sess.ID, proj.ID)
	_, err = store.ExecContext(t.Context(), `UPDATE workflow_runs SET current_phase = ?, revision = 7 WHERE id = ?`, phase, runID)
	testutil.FailErr(t, "set workflow run phase and revision", err)
	run := &wire.WorkflowRun{ID: runID, SessionID: sess.ID, ProjectID: proj.ID, CurrentPhase: phase, Revision: 7}
	varsEntry7 := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
		EntryID: 7, Kind: runstate.PhaseWakeEntry, Phase: phase,
	})
	testutil.FailErr(t, "stamp entry 7", app.Workflows.Store.State.UpdateVars(t.Context(), run, dir, varsEntry7))

	gotEntry, legacy, err := obligation.EntryID(t.Context(), runID, phase)
	testutil.FailErr(t, "EntryID for visit 7", err)
	if legacy || gotEntry != 7 {
		t.Fatalf("wired EntryID(visit 7) = (%d, legacy=%t), want (7, legacy=false)", gotEntry, legacy)
	}

	testutil.FailErr(t, "OnPhaseEnter visit 7", obligation.OnPhaseEnter(t.Context(), run, gotEntry, dir, fullPassParams()))
	scans := scanbase.NewSQLStore(store)
	claimed, err := scans.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "ClaimNext visit 7", err)
	won, err := scans.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
	testutil.FailErr(t, "MarkComplete visit 7", err)
	if !won {
		t.Fatal("MarkComplete visit 7 lost")
	}
	done, err := scans.Reads.Get(t.Context(), claimed.ID)
	testutil.FailErr(t, "Get completed scan", err)
	cadence.OnTerminal(t.Context(), *done)

	st7, err := obligation.Status(t.Context(), runID, phase)
	testutil.FailErr(t, "Status visit 7", err)
	if st7.Status != "complete" {
		t.Fatalf("status on visit 7 = %q (err=%q), want complete", st7.Status, st7.Error)
	}

	// Advancing to a second visit of the same phase must invalidate visit 7's scan.
	_, err = store.ExecContext(t.Context(), `UPDATE workflow_runs SET revision = 8 WHERE id = ?`, runID)
	testutil.FailErr(t, "advance workflow run revision to 8", err)
	run8 := &wire.WorkflowRun{ID: runID, SessionID: sess.ID, ProjectID: proj.ID, CurrentPhase: phase, Revision: 8}
	varsEntry8 := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
		EntryID: 8, Kind: runstate.PhaseWakeEntry, Phase: phase,
	})
	testutil.FailErr(t, "stamp entry 8", app.Workflows.Store.State.UpdateVars(t.Context(), run8, dir, varsEntry8))

	gotEntry8, legacy8, err := obligation.EntryID(t.Context(), runID, phase)
	testutil.FailErr(t, "EntryID for visit 8", err)
	if legacy8 || gotEntry8 != 8 {
		t.Fatalf("wired EntryID(visit 8) = (%d, legacy=%t), want (8, legacy=false)", gotEntry8, legacy8)
	}
	st8, err := obligation.Status(t.Context(), runID, phase)
	testutil.FailErr(t, "Status visit 8", err)
	if st8.Status == "complete" {
		t.Fatalf("status on visit 8 reused visit 7's scan pass: %+v", st8)
	}
}

// coordinatorContext builds sessA's tool context and binds its record readers.
func (f *scanPassApp) coordinatorContext(t *testing.T) tools.ToolContext {
	t.Helper()
	tctx, err := f.app.Sessions.Manager.ToolContext.Build(t.Context(), f.sessA, "coordinator", inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build sessA", err)
	testutil.FailErr(t, "BindRecords sessA", tctx.Host.BindRecords(t.Context(), &tctx))
	if tctx.Host.Databases == nil {
		t.Fatal("expected non-nil workspace.Frame for sessA")
	}
	return tctx
}

// bindsScanPasses reports whether a root and epoch lead to scan pass rows.
func bindsScanPasses(tctx tools.ToolContext, rootID string, epoch int64) bool {
	readers := tctx.Host.RootRecordReaders(rootID, strconv.FormatInt(epoch, 10))
	return readers != nil && readers.ScanPasses != nil
}

func TestApplicationScanPassRequiresCompleteCoverageOfBothRoots(t *testing.T) {
	f := newScanPassApp(t, repochange.SettleUnsettled)
	f.requireStatus(t, "wf-app-p1-a", wire.ObligationStatusFailed)
}

func TestApplicationScanPassAnswersEachSessionByWhatItMaySee(t *testing.T) {
	f := newScanPassApp(t, repochange.SettleQuiet)
	f.requireStatus(t, "wf-app-p1-a", wire.ObligationStatusComplete)
	f.requireStatus(t, "wf-app-p1-b", wire.ObligationStatusFailed)
	var shared, app *scanbase.PassRootProof
	for _, proof := range f.proofs(t) {
		if proof.Audience != scanbase.SessionProofAudience(f.sessB.ID) {
			continue
		}
		switch proof.RootID {
		case f.sharedRootID:
			shared = &proof
		case f.appRootID:
			app = &proof
		}
	}
	if shared == nil || shared.Withheld || !shared.Complete {
		t.Fatalf("sessB shared proof = %+v, want complete unwithheld", shared)
	}
	if app == nil || !app.Withheld || app.Complete {
		t.Fatalf("sessB app proof = %+v, want withheld incomplete", app)
	}

	statusP2, err := f.obligation.Status(t.Context(), "wf-app-p2", "verify")
	testutil.FailErr(t, "Status sessP2", err)
	if statusP2.Status == wire.ObligationStatusComplete {
		t.Fatal("proj2 completed using proj1's scan on shared path")
	}

	// The host's own completion does not depend on what any session may see.
	passes, err := f.scans.FullPasses.ListPassesWithScansForProject(t.Context(), f.proj1.ID, scanbase.PassStatusOptions{})
	testutil.FailErr(t, "ListPassesWithScansForProject proj1 after", err)
	if len(passes) != 1 || passes[0].Pass.State != "settled" || !passes[0].Pass.Complete {
		t.Fatalf("proj1 host pass state = %+v, want settled complete", passes)
	}
}

func TestApplicationScanReadersFollowTheProjectsRoots(t *testing.T) {
	f := newScanPassApp(t, repochange.SettleQuiet)
	f.requireStatus(t, "wf-app-p1-a", wire.ObligationStatusComplete)
	stored := f.proofs(t)
	tctx := f.coordinatorContext(t)
	frame := tctx.Host.Databases
	if frame.Epoch() != int64(f.proj1.RootsGeneration) {
		t.Fatalf("frame.Epoch() = %d, want proj1.RootsGeneration %d", frame.Epoch(), f.proj1.RootsGeneration)
	}
	entries := frame.Entries()
	i := slices.IndexFunc(entries, func(e workspace.Entry) bool { return e.RootID() == f.appRootID })
	if i < 0 || entries[i].Key == "" {
		t.Fatalf("app root %s not found in workspace.Frame entries", f.appRootID)
	}
	if bindsScanPasses(tctx, entries[i].Key, frame.Epoch()) {
		t.Fatal("opaque storage key bound ScanPasses reader")
	}
	if !bindsScanPasses(tctx, f.appRootID, frame.Epoch()) {
		t.Fatal("authenticated logical root + frame epoch failed to bind ScanPasses")
	}
	passRows, _, err := tctx.Host.RootRecordReaders(f.appRootID, strconv.FormatInt(frame.Epoch(), 10)).ScanPasses(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "ScanPasses live", err)
	if len(passRows) != 1 || passRows[0].PassId != f.pass1 || passRows[0].Complete != 1 {
		t.Fatalf("ScanPasses live = %+v, want 1 complete proj1 pass", passRows)
	}
	assertRootScanAnswers(t, tctx, frame.Epoch(), f.sharedRootID, f.appRootID, f.pass1, stored)

	// Attaching another root moves the project to a new root set, but the roots
	// it already had are still the ones the pass covered.
	_, err = f.projects.AttachRoot(t.Context(), f.proj1.ID, project.AttachRootParams{Path: t.TempDir(), Label: "later"})
	testutil.FailErr(t, "attach later root", err)
	tctx = f.coordinatorContext(t)
	epoch := tctx.Host.Databases.Epoch()
	if epoch == frame.Epoch() {
		t.Fatal("attaching a root did not move the frame epoch")
	}
	assertRootScanAnswers(t, tctx, epoch, f.sharedRootID, f.appRootID, f.pass1, stored)
	f.requireStatus(t, "wf-app-p1-a", wire.ObligationStatusComplete)

	// Detaching a root retires every reader bound to the root set it left.
	_, err = f.projects.DetachRoot(t.Context(), f.proj1.ID, f.appRootID)
	testutil.FailErr(t, "DetachRoot app root", err)
	if bindsScanPasses(tctx, f.appRootID, epoch) {
		t.Fatal("detached/stale root still bound ScanPasses reader")
	}
	if bindsScanPasses(tctx, f.sharedRootID, epoch) {
		t.Fatal("stale frame epoch still bound ScanPasses reader after RootsGeneration advanced")
	}
}

func TestApplicationScanStatusListsOnlyItsProjectsPasses(t *testing.T) {
	f := newScanPassApp(t, repochange.SettleQuiet)
	readers := f.coordinatorContext(t).Host.RecordReaders
	// The scan and coordination binders both add to the one set of readers.
	if readers == nil || readers.ScanStatus == nil || readers.Workers == nil {
		t.Fatalf("session readers = %+v, want scan status beside workers", readers)
	}
	rows, _, err := readers.ScanStatus(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "ScanStatus proj1", err)
	if len(rows) == 0 {
		t.Fatal("expected non-empty ScanStatus rows for proj1")
	}
	for _, row := range rows {
		if row.PassId != f.pass1 {
			t.Fatalf("ScanStatus leaked non-proj1 pass %q", row.PassId)
		}
	}
}

// assertRootScanAnswers reads both roots of a completed pass as the coordinator:
// the shared root in full, with the proof the pass stored for this session, and
// the app root without the finding its profile may not read.
func assertRootScanAnswers(t *testing.T, tctx tools.ToolContext, epoch int64, sharedID, appID, passID string, stored []scanbase.PassRootProof) {
	t.Helper()
	pass := recordrelations.Request{Equal: map[string]any{"pass_id": passID}}
	read := func(tctx tools.ToolContext, rootID string) *recordrelations.Readers {
		readers := tctx.Host.RootRecordReaders(rootID, strconv.FormatInt(epoch, 10))
		if readers == nil || readers.ScanTotalsForPass == nil {
			t.Fatalf("root %s has no scan readers at epoch %d", rootID, epoch)
		}
		return readers
	}
	durable := ""
	for _, proof := range stored {
		if proof.RootID == sharedID && proof.Audience == scanbase.SessionProofAudience(tctx.Identity.SessionID) {
			durable = proof.ProofDigest
		}
	}
	totalsOf := func(readers *recordrelations.Readers) []recordrelations.ScanTotalsForPassRow {
		rows, _, err := readers.ScanTotalsForPass(t.Context(), pass)
		testutil.FailErr(t, "root totals", err)
		return slices.DeleteFunc(rows, func(row recordrelations.ScanTotalsForPassRow) bool { return row.FindingCount == 0 })
	}
	shared := totalsOf(read(tctx, sharedID))
	if len(shared) != 1 || shared[0].ScopeComplete != 1 || durable == "" || shared[0].ProofDigest != durable {
		t.Fatalf("shared root totals = %+v, want one whole count proven by %q", shared, durable)
	}
	appReaders := read(tctx, appID)
	totals := totalsOf(appReaders)
	if len(totals) != 1 || totals[0].FindingCount != 1 || totals[0].Withheld != 1 || totals[0].IsSubtotal != 1 || totals[0].ScopeComplete != 0 {
		t.Fatalf("app root totals = %+v, want one finding of a withheld subtotal", totals)
	}
	findings, _, err := appReaders.ScanFindings(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "app root findings", err)
	if len(findings) != 1 || findings[0].Path == nil || *findings[0].Path != "file.go" {
		t.Fatalf("app root findings = %+v, want only file.go", findings)
	}
	run, _, err := appReaders.ScanGroups(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "app root groups", err)
	if len(run) != 1 || run[0].FindingCount != 1 || run[0].InventoryRevision == nil {
		t.Fatalf("app root groups = %+v, want one finding of the session's run", run)
	}

	unknown := tctx
	unknown.Identity.Agent = "no-such-profile"
	testutil.FailErr(t, "bind an unknown profile", unknown.Host.BindRecords(t.Context(), &unknown))
	if rows, _, err := read(unknown, sharedID).ScanFindings(t.Context(), recordrelations.Request{}); err == nil || len(rows) != 0 {
		t.Fatalf("a profile without a read filter got %d findings, err %v", len(rows), err)
	}
}
