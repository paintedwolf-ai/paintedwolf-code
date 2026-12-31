package workflowadmin_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type gatedFullRequester struct {
	next            scan.FullScanRequester
	mu              sync.Mutex
	armedBefore     bool
	beforeObserved  chan struct{}
	beforeRelease   chan struct{}
	armedInside     bool
	insideObserved  chan struct{}
	insideRelease   chan struct{}
	guardReached    chan struct{}
	beforeAdmitHook func(context.Context)
	afterAdmitHook  func()
	sawGuardOnEnter bool
}

func (g *gatedFullRequester) RequestFull(ctx context.Context, projectDir string, scannerIDs []string, trigger wire.ScanTrigger, bind scan.FullScanContext) (scan.FullPass, error) {
	g.mu.Lock()
	if bind.GuardAdmission != nil {
		g.sawGuardOnEnter = true
	}
	armedBefore := g.armedBefore
	if armedBefore {
		g.armedBefore = false
	}
	armedInside := g.armedInside
	if armedInside {
		g.armedInside = false
	}
	beforeObserved, beforeRelease := g.beforeObserved, g.beforeRelease
	insideObserved, insideRelease := g.insideObserved, g.insideRelease
	guardReached := g.guardReached
	g.guardReached = nil
	beforeAdmitHook := g.beforeAdmitHook
	afterAdmitHook := g.afterAdmitHook
	g.mu.Unlock()

	if armedBefore {
		close(beforeObserved)
		<-beforeRelease
	}
	if guardReached != nil && bind.GuardAdmission != nil {
		orig := bind.GuardAdmission
		bind.GuardAdmission = func(admitCtx context.Context, admit func(context.Context) error) (bool, error) {
			close(guardReached)
			return orig(admitCtx, admit)
		}
	}
	if armedInside && bind.GuardAdmission != nil {
		orig := bind.GuardAdmission
		bind.GuardAdmission = func(admitCtx context.Context, admit func(context.Context) error) (bool, error) {
			return orig(admitCtx, func(innerCtx context.Context) error {
				close(insideObserved)
				<-insideRelease
				if beforeAdmitHook != nil {
					beforeAdmitHook(innerCtx)
				}
				err := admit(innerCtx)
				if err == nil && afterAdmitHook != nil {
					afterAdmitHook()
				}
				return err
			})
		}
	}
	return g.next.RequestFull(ctx, projectDir, scannerIDs, trigger, bind)
}

func registerObligationTestManifest(wfMgr *workflow.RunManager, manifest workflowdef.Manifest) {
	m := workflowdef.FinalizeManifest(manifest)
	all := wfMgr.Resolver.Overlay.All()
	if all == nil {
		all = map[string]workflowdef.Manifest{}
	}
	all[m.ID+"@"+m.Version] = m
	wfMgr.Resolver.Overlay = workflowdef.NewRegistry(all)
}

func TestObligationEntryIdentityAndNoOpPendingReconcile(t *testing.T) {
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sqlDB := f.sessions.DB()
	projectDir := f.workDir
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o600))

	scanStore := scan.NewSQLStore(sqlDB)
	coord := scantest.Coordinator(t, scanStore, nil)
	reg := &scannerfixture.MockRegistry{Scanners: []scan.CodeScanner{
		&scannerfixture.MockScanner{IDVal: "lycaon-sast", CategoryList: []wire.ScanCategory{wire.ScanCategorySAST, wire.ScanCategorySecurity}},
	}}
	gates := scancfg.DefaultGatesConfig()
	triggers := &scan.TriggerService{Coordinator: coord, Registry: reg, Gates: gates}
	cadenceSvc := scancadence.New(scanStore, coord, reg, nil, gates, triggers)

	scanOb := &scan.WorkflowObligation{
		Triggers: triggers,
		Reads:    scanStore.Reads,
		Passes:   scanStore.FullPasses,
		Full:     cadenceSvc,
		Runs:     wfMgr.Store.Runs.Get,
		Params:   wfMgr.Obligations.ObligationParams,
		EntryID:  wfMgr.Obligations.EntryID,
		ProjectRoots: func(context.Context, string) ([]string, error) {
			return []string{projectDir}, nil
		},
	}
	wfMgr.Obligations.Register(scanOb)

	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	registerObligationTestManifest(wfMgr, workflowdef.Manifest{
		ID: "obligation-entry-reconcile-flow", Version: "1.0.0", Name: "Obligation Entry Reconcile Flow",
		Phases:   []string{"verify", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "verify", ActivityLabel: "Verify",
				OnEnter: workflowdef.PhaseOnEnter{
					PromptCoordinator: true,
					Obligations: []workflowdef.ObligationDef{
						{Kind: scan.WorkflowObligationKind, Params: map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}},
					},
				},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"obligation_settled:scan", "separate_ready_gate"},
				Next:         "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	sess, err := f.handler.Topology.Sessions.Chats.CreateForProject(ctx, f.project.ID, wire.SessionPostureBuild)
	testutil.FailErr(t, "CreateForProject", err)
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "obligation-entry-reconcile-flow", WorkflowVersion: "1.0.0", Request: "verify",
	})
	testutil.FailErr(t, "StartHuman", err)

	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	entry1 := runstate.PhaseWakeFromVars(vars1, run).EntryID
	manifest, err := wfMgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "Resolver.ForRun", err)
	def, _ := manifest.PhaseByID("verify")

	// Start entry 1 pass and establish stable pending summary.
	testutil.FailErr(t, "TriggerOnEnter entry 1", wfMgr.Obligations.TriggerOnEnter(ctx, run, entry1, projectDir, def))

	// Unchanged pending reconcile must not bump SQL revision or break expected-revision actions.
	runBefore, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload runBefore", err)
	revBefore := runBefore.Revision
	var outboxBefore int
	_ = sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox`).Scan(&outboxBefore)

	testutil.FailErr(t, "EnsureOnEnter unchanged pending", wfMgr.Obligations.EnsureOnEnter(ctx, runBefore, entry1, projectDir, def))

	runAfter, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload runAfter", err)
	var outboxAfter int
	_ = sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox`).Scan(&outboxAfter)
	if runAfter.Revision != revBefore || outboxAfter != outboxBefore {
		t.Fatalf("unchanged pending reconcile mutated state: rev %d->%d outbox %d->%d", revBefore, runAfter.Revision, outboxBefore, outboxAfter)
	}
	// Expected-revision action using runBefore still succeeds.
	snapVars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars snap", err)
	snapVars = runstate.SetHostVar(snapVars, "expected_rev_probe", "ok")
	testutil.FailErr(t, "expected-revision UpdateVars after no-op reconcile", wfMgr.Store.State.UpdateVars(ctx, runBefore, projectDir, snapVars))

	// Timeout bound scanner for entry 1 and notify terminal.
	passes1, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry1)
	testutil.FailErr(t, "passes1", err)
	scanID1 := passes1[0].Members[0].Scan.ID
	_, err = sqlDB.ExecContext(ctx,
		`UPDATE code_scans SET status = ?, error = ?, completed_at = ? WHERE id = ?`,
		string(wire.CodeScanStatusFailed), "scanner timed out", time.Now().UTC().Format(time.RFC3339Nano), scanID1,
	)
	testutil.FailErr(t, "mark scan 1 timed out", err)
	testutil.FailErr(t, "RecordObligationTerminal", wfMgr.Obligations.RecordObligationTerminal(ctx, run.ID, scan.WorkflowObligationKind))

	// Durable JSON numeric round-trip check: entry_id is stamped and preserved.
	varsAfterFail, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after fail", err)
	assertObligationFailedRoundTripAndLegacy(t, varsAfterFail, entry1)

	// Stale untagged summary on a stamped entry must NOT block reentry or settle gate.
	run, err = wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	entry2 := run.Revision + 1
	untaggedFailVars := runstate.SetHostVar(varsAfterFail, "obligations.scan", map[string]any{
		"status": wire.ObligationStatusFailed,
		"error":  "stale untagged failure",
	})
	varsEntry2 := runstate.StampPhaseWake(untaggedFailVars, runstate.PhaseWakeRecord{
		EntryID:       entry2,
		Kind:          runstate.PhaseWakeReenter,
		Phase:         "verify",
		PreviousPhase: "verify",
		WakeOwed:      true,
	})
	testutil.FailErr(t, "commit reentry entry 2", wfMgr.Store.State.UpdateVars(ctx, run, projectDir, varsEntry2))
	if conditions.ObligationFailedInVars(varsEntry2, scan.WorkflowObligationKind) {
		t.Fatal("stale untagged failure must not match stamped entry 2")
	}
	statusBefore, err := scanOb.Status(ctx, run.ID, "verify")
	testutil.FailErr(t, "scanOb.Status entry 2", err)
	if conditions.ObligationSettled(statusBefore, varsEntry2, scan.WorkflowObligationKind) {
		t.Fatal("stale untagged failure must not settle empty entry 2 gate")
	}

	// EnsureOnEnter starts the exact new scan pass for entry 2 and updates summary once.
	testutil.FailErr(t, "EnsureOnEnter entry 2", wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, projectDir, def))
	passes2, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "passes2", err)
	if len(passes2) != 1 {
		t.Fatalf("entry 2 passes = %d, want 1", len(passes2))
	}
}

func assertObligationFailedRoundTripAndLegacy(t *testing.T, varsAfterFail map[string]any, entry1 int64) {
	t.Helper()
	rawJSON, err := json.Marshal(varsAfterFail)
	testutil.FailErr(t, "marshal vars", err)
	var roundTripped map[string]any
	testutil.FailErr(t, "unmarshal vars", json.Unmarshal(rawJSON, &roundTripped))
	if !conditions.ObligationFailedInVars(roundTripped, scan.WorkflowObligationKind) {
		t.Fatalf("expected ObligationFailedInVars = true for matching entry %d after JSON round-trip", entry1)
	}

	// Reused effective entry (pause/resume retaining obligation_entry_id=entry1) still honors failure.
	reusedVars := runstate.StampPhaseWake(roundTripped, runstate.PhaseWakeRecord{
		EntryID:           entry1 + 10,
		ObligationEntryID: entry1,
		Kind:              runstate.PhaseWakeResume,
		Phase:             "verify",
		WakeOwed:          true,
	})
	if !conditions.ObligationFailedInVars(reusedVars, scan.WorkflowObligationKind) {
		t.Fatal("expected reused effective obligation_entry_id to retain entry 1 failure")
	}

	// True legacy control (no phase_wake): untagged failure is honored.
	legacyVars := map[string]any{
		"obligations": map[string]any{
			"scan": map[string]any{"status": wire.ObligationStatusFailed, "error": "legacy"},
		},
	}
	if !conditions.ObligationFailedInVars(legacyVars, scan.WorkflowObligationKind) {
		t.Fatal("expected true legacy untagged failure to be honored")
	}
}

func setupObligationAdmissionFixture(t *testing.T, flowID string) (*routesFixture, *scan.SQLStore, *scancadence.Service, *gatedFullRequester, *wire.WorkflowRun, workflowdef.PhaseDef, *[]string) {
	t.Helper()
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sqlDB := f.sessions.DB()
	projectDir := f.workDir
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o600))

	scanStore := scan.NewSQLStore(sqlDB)
	coord := scantest.Coordinator(t, scanStore, nil)
	reg := &scannerfixture.MockRegistry{Scanners: []scan.CodeScanner{
		&scannerfixture.MockScanner{IDVal: "lycaon-sast", CategoryList: []wire.ScanCategory{wire.ScanCategorySAST, wire.ScanCategorySecurity}},
	}}
	gates := scancfg.DefaultGatesConfig()
	triggers := &scan.TriggerService{Coordinator: coord, Registry: reg, Gates: gates}
	cadenceSvc := scancadence.New(scanStore, coord, reg, nil, gates, triggers)

	var preemptMu sync.Mutex
	var preempted []string
	cadenceSvc.Preempt = func(_ context.Context, scanID, reason string) {
		preemptMu.Lock()
		preempted = append(preempted, scanID+":"+reason)
		preemptMu.Unlock()
	}

	gatedFull := &gatedFullRequester{
		next:           cadenceSvc,
		beforeObserved: make(chan struct{}),
		beforeRelease:  make(chan struct{}),
		insideObserved: make(chan struct{}),
		insideRelease:  make(chan struct{}),
	}
	realOb := &scan.WorkflowObligation{
		Triggers: triggers,
		Reads:    scanStore.Reads,
		Passes:   scanStore.FullPasses,
		Full:     gatedFull,
		Runs:     wfMgr.Store.Runs.Get,
		Params:   wfMgr.Obligations.ObligationParams,
		EntryID:  wfMgr.Obligations.EntryID,
		ProjectRoots: func(context.Context, string) ([]string, error) {
			return []string{projectDir}, nil
		},
	}
	// Register production WorkflowObligation directly so Obligations.runOnEnter
	// wires WithWorkflowAdmissionGuard into WorkflowObligation.OnPhaseEnter.
	wfMgr.Obligations.Register(realOb)

	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	registerObligationTestManifest(wfMgr, workflowdef.Manifest{
		ID: flowID, Version: "1.0.0", Name: flowID,
		Phases:   []string{"verify", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "verify", ActivityLabel: "Verify",
				OnEnter: workflowdef.PhaseOnEnter{
					PromptCoordinator: true,
					Obligations: []workflowdef.ObligationDef{
						{Kind: scan.WorkflowObligationKind, Params: map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}},
					},
				},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"obligation_settled:scan", "separate_ready_gate"},
				Next:         "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	sess, err := f.handler.Topology.Sessions.Chats.CreateForProject(ctx, f.project.ID, wire.SessionPostureBuild)
	testutil.FailErr(t, "CreateForProject", err)
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: flowID, WorkflowVersion: "1.0.0", Request: "verify",
	})
	testutil.FailErr(t, "StartHuman", err)
	manifest, err := wfMgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "Resolver.ForRun", err)
	def, _ := manifest.PhaseByID("verify")
	return f, scanStore, cadenceSvc, gatedFull, run, def, &preempted
}

func TestObligationAdmissionRejectsCancelFirstAndReentryFirstBeforeDurableEffects(t *testing.T) {
	t.Run("cancel_first_leaves_no_pass_owed_work_binding_or_preemption", testObligationAdmissionCancelFirst)
	t.Run("same_name_reentry_first_rejects_stale_entry_admission", testObligationAdmissionReentryFirst)
	t.Run("reused_effective_obligation_rejects_stale_physical_entry_and_admits_current", testObligationAdmissionReusedEffective)
	t.Run("cancel_serializes_with_guarded_admission_boundary", testObligationAdmissionCancelSerializesWithGuard)
	t.Run("simultaneous_ensure_admits_single_pass", testObligationAdmissionSimultaneousEnsure)
	t.Run("admission_first_control_admits_before_cancel", testObligationAdmissionFirstBeforeCancel)
}

func testObligationAdmissionCancelFirst(t *testing.T) {
	f, scanStore, _, gated, run, def, preempted := setupObligationAdmissionFixture(t, "cancel-first-flow")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	run, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	entry2 := run.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry2", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars2))

	gated.mu.Lock()
	gated.armedBefore = true
	gated.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, f.workDir, def)
	}()
	select {
	case <-gated.beforeObserved:
	case err := <-done:
		t.Fatalf("EnsureOnEnter returned early: %v", err)
	}

	_, err = wfMgr.Controls.Cancel(ctx, run.ID, "")
	testutil.FailErr(t, "Cancel", err)
	close(gated.beforeRelease)
	testutil.FailErr(t, "EnsureOnEnter after cancel", <-done)

	gated.mu.Lock()
	sawGuard := gated.sawGuardOnEnter
	gated.mu.Unlock()
	if !sawGuard {
		t.Fatalf("production WorkflowObligation.OnPhaseEnter did not forward GuardAdmission")
	}

	passes, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "FullPassesForWorkflowEntry", err)
	if len(passes) != 0 {
		t.Fatalf("cancel-first admitted %d passes for entry %d, want 0", len(passes), entry2)
	}
	if len(*preempted) != 0 {
		t.Fatalf("cancel-first preempted %v, want none", *preempted)
	}
	canonical, err := scan.CanonicalPath(f.workDir)
	testutil.FailErr(t, "CanonicalPath", err)
	series, err := scanStore.Series.ListSeriesForPath(ctx, canonical)
	testutil.FailErr(t, "ListSeriesForPath", err)
	for _, row := range series {
		if row.DesiredPassID != "" || row.DispatchPassID != "" {
			t.Fatalf("cancel-first left owed full pass (desired=%q dispatch=%q) on series %+v", row.DesiredPassID, row.DispatchPassID, row)
		}
	}
}

func testObligationAdmissionReentryFirst(t *testing.T) {
	f, scanStore, _, gated, run, def, _ := setupObligationAdmissionFixture(t, "reentry-first-flow")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	run, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	entry2 := run.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry2", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars2))

	gated.mu.Lock()
	gated.armedBefore = true
	gated.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, f.workDir, def)
	}()
	select {
	case <-gated.beforeObserved:
	case err := <-done:
		t.Fatalf("EnsureOnEnter returned early: %v", err)
	}

	// Commit a newer same-name reentry (entry3) before entry2 resumes.
	runCur, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload runCur", err)
	entry3 := runCur.Revision + 1
	vars3 := runstate.StampPhaseWake(vars2, runstate.PhaseWakeRecord{
		EntryID: entry3, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry3", wfMgr.Store.State.UpdateVars(ctx, runCur, f.workDir, vars3))

	close(gated.beforeRelease)
	testutil.FailErr(t, "EnsureOnEnter stale entry2", <-done)

	passes2, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "passes2", err)
	if len(passes2) != 0 {
		t.Fatalf("same-name reentry-first admitted %d passes for stale entry %d, want 0", len(passes2), entry2)
	}
}

func testObligationAdmissionReusedEffective(t *testing.T) {
	f, scanStore, _, gated, run, def, _ := setupObligationAdmissionFixture(t, "reused-effective-flow")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	run, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	entry2 := run.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry2", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars2))

	gated.mu.Lock()
	gated.armedBefore = true
	gated.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, f.workDir, def)
	}()
	select {
	case <-gated.beforeObserved:
	case err := <-done:
		t.Fatalf("EnsureOnEnter returned early: %v", err)
	}

	// Commit a newer physical entry (entry3) that reuses effective ObligationEntryID = entry2.
	runCur, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload runCur", err)
	entry3 := runCur.Revision + 1
	vars3 := runstate.StampPhaseWake(vars2, runstate.PhaseWakeRecord{
		EntryID: entry3, ObligationEntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry3 reusing effective entry2", wfMgr.Store.State.UpdateVars(ctx, runCur, f.workDir, vars3))

	// Release stale physical entry2: must be rejected even though effective ID is still entry2.
	close(gated.beforeRelease)
	testutil.FailErr(t, "EnsureOnEnter stale physical entry2", <-done)

	passes2, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "passes2 after stale physical entry", err)
	if len(passes2) != 0 {
		t.Fatalf("stale physical entry %d admitted %d passes despite reused effective entry %d, want 0", entry2, len(passes2), entry2)
	}

	// Now current physical entry3 (reusing effective entry2) must admit cleanly.
	testutil.FailErr(t, "EnsureOnEnter current physical entry3", wfMgr.Obligations.EnsureOnEnter(ctx, runCur, entry3, f.workDir, def))
	passes2, err = scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "passes2 after current physical entry3", err)
	if len(passes2) != 1 {
		t.Fatalf("current physical entry %d reusing effective entry %d admitted %d passes, want 1", entry3, entry2, len(passes2))
	}
}

func testObligationAdmissionCancelSerializesWithGuard(t *testing.T) {
	f, scanStore, _, gated, run, def, _ := setupObligationAdmissionFixture(t, "guarded-boundary-flow")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	run, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	entry2 := run.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry2", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars2))

	gated.mu.Lock()
	gated.armedInside = true
	gated.mu.Unlock()

	admitDone := make(chan error, 1)
	go func() {
		admitDone <- wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, f.workDir, def)
	}()
	select {
	case <-gated.insideObserved:
	case err := <-admitDone:
		t.Fatalf("EnsureOnEnter returned before entering admission guard: %v", err)
	}

	// Start Cancel while GuardAdmission holds the per-run lock inside RequestFull,
	// and synchronize until Cancel has actually entered Controls before releasing.
	cancelReached := make(chan struct{})
	origCtrlRuns := wfMgr.Controls.Runs
	wfMgr.Controls.Runs = &notifyGetRunReader{RunReader: origCtrlRuns, entered: cancelReached}
	defer func() { wfMgr.Controls.Runs = origCtrlRuns }()

	cancelDone := make(chan error, 1)
	go func() {
		_, cErr := wfMgr.Controls.Cancel(ctx, run.ID, "")
		cancelDone <- cErr
	}()

	testutil.AwaitClosed(t, "Cancel entered before session lock", cancelReached)
	// Cancel cannot complete before GuardAdmission releases the per-run lock.
	select {
	case err := <-cancelDone:
		t.Fatalf("Cancel completed while GuardAdmission still held per-run lock (err=%v)", err)
	default:
	}

	close(gated.insideRelease)
	testutil.FailErr(t, "EnsureOnEnter", <-admitDone)
	testutil.FailErr(t, "Cancel", <-cancelDone)

	finalRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload final run", err)
	if finalRun.Status != wire.WorkflowRunStatusCanceled {
		t.Fatalf("final run status = %s, want canceled", finalRun.Status)
	}
	passes2, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "passes2", err)
	if len(passes2) != 1 {
		t.Fatalf("admission-first serialized pass count = %d, want 1", len(passes2))
	}
}

func testObligationAdmissionSimultaneousEnsure(t *testing.T) {
	f, scanStore, _, gated, run, def, _ := setupObligationAdmissionFixture(t, "simultaneous-ensure-flow")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	run, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	entry2 := run.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry2", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars2))

	// Hold the first EnsureOnEnter inside GuardAdmission so the second EnsureOnEnter
	// is forced to contend on the session lock before the first finishes.
	gated.mu.Lock()
	gated.armedInside = true
	gated.mu.Unlock()

	err1 := make(chan error, 1)
	go func() {
		err1 <- wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, f.workDir, def)
	}()
	select {
	case <-gated.insideObserved:
	case e := <-err1:
		t.Fatalf("first EnsureOnEnter returned before entering admission guard: %v", e)
	}

	secondReached := make(chan struct{})
	origObRuns := wfMgr.Obligations.Runs
	wfMgr.Obligations.Runs = &notifyGetRunsRepo{RunsRepository: origObRuns, entered: secondReached}
	defer func() { wfMgr.Obligations.Runs = origObRuns }()

	err2 := make(chan error, 1)
	go func() {
		err2 <- wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, f.workDir, def)
	}()
	testutil.AwaitClosed(t, "second EnsureOnEnter contended on admission", secondReached)
	select {
	case e := <-err2:
		t.Fatalf("second EnsureOnEnter completed while first still held admission lock (err=%v)", e)
	default:
	}

	close(gated.insideRelease)
	testutil.FailErr(t, "first EnsureOnEnter", <-err1)
	testutil.FailErr(t, "second EnsureOnEnter", <-err2)
	passes2, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "passes2", err)
	if len(passes2) != 1 {
		t.Fatalf("simultaneous EnsureOnEnter admitted %d passes for entry %d, want 1", len(passes2), entry2)
	}
}

func testObligationAdmissionFirstBeforeCancel(t *testing.T) {
	f, scanStore, _, _, run, def, _ := setupObligationAdmissionFixture(t, "admission-first-flow")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	run, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	entry2 := run.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry2", wfMgr.Store.State.UpdateVars(ctx, run, f.workDir, vars2))

	// Admission completes while run is live, before cancellation.
	testutil.FailErr(t, "EnsureOnEnter admission-first", wfMgr.Obligations.EnsureOnEnter(ctx, run, entry2, f.workDir, def))
	passes2, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entry2)
	testutil.FailErr(t, "passes2 before cancel", err)
	if len(passes2) != 1 {
		t.Fatalf("admission-first admitted %d passes for live entry %d, want 1", len(passes2), entry2)
	}
	_, err = wfMgr.Controls.Cancel(ctx, run.ID, "")
	testutil.FailErr(t, "Cancel after admission", err)
}

type failOnceScaffoldVarsRepo struct {
	runstate.RunsRepository
	mu     sync.Mutex
	failed bool
	err    error
}

func (r *failOnceScaffoldVarsRepo) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	r.mu.Lock()
	shouldFail := !r.failed
	if shouldFail {
		r.failed = true
	}
	err := r.err
	r.mu.Unlock()
	if shouldFail {
		return nil, err
	}
	return r.RunsRepository.GetScaffoldVars(ctx, runID)
}

type recordingTreeCanceler struct {
	workflowlifecycle.TreeCancellation
	onEnter func(target *wire.WorkflowRun)
}

func (r *recordingTreeCanceler) CancelActiveTree(
	ctx context.Context,
	target *wire.WorkflowRun,
	reason string,
	posture wire.SessionPosture,
	teardowns map[string]*runstate.TeardownIntent,
) ([]wire.WorkflowRun, error) {
	if r.onEnter != nil {
		r.onEnter(target)
	}
	return r.TreeCancellation.CancelActiveTree(ctx, target, reason, posture, teardowns)
}

type recordingStartActivator struct {
	workflowlifecycle.StartRepository
	onEnter func(active *wire.WorkflowRun)
}

func (r *recordingStartActivator) ActivateStart(
	ctx context.Context,
	operationID, inputDigest string,
	active, replacement *wire.WorkflowRun,
	mutation runstate.StartMutation,
) ([]wire.WorkflowRun, error) {
	if r.onEnter != nil {
		r.onEnter(active)
	}
	return r.StartRepository.ActivateStart(ctx, operationID, inputDigest, active, replacement, mutation)
}

func setupParentChildObligationFixture(t *testing.T, prefix string) (*routesFixture, *scan.SQLStore, *gatedFullRequester, *wire.WorkflowRun, *wire.WorkflowRun, workflowdef.PhaseDef) {
	t.Helper()
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sqlDB := f.sessions.DB()
	projectDir := f.workDir
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o600))

	scanStore := scan.NewSQLStore(sqlDB)
	coord := scantest.Coordinator(t, scanStore, nil)
	reg := &scannerfixture.MockRegistry{Scanners: []scan.CodeScanner{
		&scannerfixture.MockScanner{IDVal: "lycaon-sast", CategoryList: []wire.ScanCategory{wire.ScanCategorySAST, wire.ScanCategorySecurity}},
	}}
	gates := scancfg.DefaultGatesConfig()
	triggers := &scan.TriggerService{Coordinator: coord, Registry: reg, Gates: gates}
	cadenceSvc := scancadence.New(scanStore, coord, reg, nil, gates, triggers)

	gatedFull := &gatedFullRequester{
		next:           cadenceSvc,
		beforeObserved: make(chan struct{}),
		beforeRelease:  make(chan struct{}),
		insideObserved: make(chan struct{}),
		insideRelease:  make(chan struct{}),
	}
	realOb := &scan.WorkflowObligation{
		Triggers: triggers,
		Reads:    scanStore.Reads,
		Passes:   scanStore.FullPasses,
		Full:     gatedFull,
		Runs:     wfMgr.Store.Runs.Get,
		Params:   wfMgr.Obligations.ObligationParams,
		EntryID:  wfMgr.Obligations.EntryID,
		ProjectRoots: func(context.Context, string) ([]string, error) {
			return []string{projectDir}, nil
		},
	}
	wfMgr.Obligations.Register(realOb)

	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	parentFlowID := prefix + "-parent"
	childFlowID := prefix + "-child"
	registerObligationTestManifest(wfMgr, workflowdef.Manifest{
		ID: parentFlowID, Version: "1.0.0", Name: parentFlowID,
		Phases:   []string{"coordinate", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "coordinate", ActivityLabel: "Coordinate", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, CompleteWhen: "gates_satisfied", Gates: []string{"separate_ready_gate"}, Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	registerObligationTestManifest(wfMgr, workflowdef.Manifest{
		ID: childFlowID, Version: "1.0.0", Name: childFlowID,
		Phases:   []string{"verify", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "verify", ActivityLabel: "Verify",
				OnEnter: workflowdef.PhaseOnEnter{
					PromptCoordinator: true,
					Obligations: []workflowdef.ObligationDef{
						{Kind: scan.WorkflowObligationKind, Params: map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}},
					},
				},
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"obligation_settled:scan", "separate_ready_gate"},
				Next:         "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	sess, err := f.handler.Topology.Sessions.Chats.CreateForProject(ctx, f.project.ID, wire.SessionPostureBuild)
	testutil.FailErr(t, "CreateForProject", err)
	parent, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: parentFlowID, WorkflowVersion: "1.0.0", Request: "parent",
	})
	testutil.FailErr(t, "StartHuman parent", err)
	child, err := wfMgr.Children.InvokeChild(ctx, parent.ID, workflowdef.InvokeWorkflowSpec{
		WorkflowID: childFlowID, Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
	})
	testutil.FailErr(t, "InvokeChild", err)
	manifest, err := wfMgr.Resolver.ForRun(ctx, child)
	testutil.FailErr(t, "Resolver.ForRun child", err)
	def, _ := manifest.PhaseByID("verify")
	return f, scanStore, gatedFull, parent, child, def
}

func TestChildRunTreeCancelReplacementAndTransientVarsError(t *testing.T) {
	t.Run("child_run_serializes_with_parent_tree_cancel_and_unrelated_session_control", testChildRunSerializesWithParentTreeCancel)
	t.Run("child_run_refused_when_parent_tree_cancel_holds_db_write", testChildRunRefusedWhenParentTreeCancelHoldsDB)
	t.Run("child_run_serializes_with_replacement_start_cancel", testChildRunSerializesWithReplacementStart)
	t.Run("child_run_refused_when_replacement_start_holds_db_write", testChildRunRefusedWhenReplacementHoldsDB)
	t.Run("transient_get_scaffold_vars_error_on_resumed_reused_effective_entry", testTransientGetScaffoldVarsErrorOnResumedEntry)
}

func testChildRunSerializesWithParentTreeCancel(t *testing.T) {
	f, scanStore, gated, parent, child, def := setupParentChildObligationFixture(t, "child-tree-sync")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	// Unrelated session control: must not block while sessionA holds its session admission lock.
	otherSess, err := f.handler.Topology.Sessions.Chats.CreateForProject(ctx, f.project.ID, wire.SessionPostureBuild)
	testutil.FailErr(t, "CreateForProject unrelated", err)
	otherParent, err := wfMgr.Starts.StartHuman(ctx, otherSess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "child-tree-sync-parent", WorkflowVersion: "1.0.0", Request: "other",
	})
	testutil.FailErr(t, "StartHuman unrelated", err)

	child, err = wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, child.ID)
	testutil.FailErr(t, "GetScaffoldVars child", err)
	entry2 := child.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit child entry2", wfMgr.Store.State.UpdateVars(ctx, child, f.workDir, vars2))

	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(ev string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	origTrees := wfMgr.Controls.Trees
	wfMgr.Controls.Trees = &recordingTreeCanceler{
		TreeCancellation: origTrees,
		onEnter: func(target *wire.WorkflowRun) {
			if target != nil && target.ID == parent.ID {
				recordEvent("cancel_db_write_entered")
			}
		},
	}
	defer func() { wfMgr.Controls.Trees = origTrees }()

	var observedStatusBeforeAdmit wire.WorkflowRunStatus
	gated.mu.Lock()
	gated.armedInside = true
	gated.beforeAdmitHook = func(innerCtx context.Context) {
		cur, getErr := wfMgr.Store.Runs.Get(innerCtx, child.ID)
		if getErr == nil && cur != nil {
			observedStatusBeforeAdmit = cur.Status
		}
	}
	gated.afterAdmitHook = func() {
		recordEvent("child_admit_committed")
	}
	gated.mu.Unlock()

	admitDone := make(chan error, 1)
	go func() {
		admitDone <- wfMgr.Obligations.EnsureOnEnter(ctx, child, entry2, f.workDir, def)
	}()
	select {
	case <-gated.insideObserved:
	case err := <-admitDone:
		t.Fatalf("child EnsureOnEnter returned early: %v", err)
	}

	// Unrelated session cancel completes immediately while child holds its session lock.
	otherCanceled, err := wfMgr.Controls.Cancel(ctx, otherParent.ID, "unrelated cancel")
	testutil.FailErr(t, "Cancel unrelated session", err)
	if otherCanceled.Status != wire.WorkflowRunStatusCanceled {
		t.Fatalf("unrelated parent status = %s, want canceled", otherCanceled.Status)
	}

	// Parent tree cancel in the same session must enter its DB write strictly after child admission commits.
	cancelDone := make(chan error, 1)
	go func() {
		_, cErr := wfMgr.Controls.Cancel(ctx, parent.ID, "parent canceled")
		cancelDone <- cErr
	}()

	close(gated.insideRelease)
	testutil.FailErr(t, "child EnsureOnEnter", <-admitDone)
	testutil.FailErr(t, "parent Cancel", <-cancelDone)

	eventsMu.Lock()
	gotEvents := append([]string(nil), events...)
	eventsMu.Unlock()
	if len(gotEvents) != 2 || gotEvents[0] != "child_admit_committed" || gotEvents[1] != "cancel_db_write_entered" {
		t.Fatalf("event order = %v, want [child_admit_committed cancel_db_write_entered]", gotEvents)
	}
	if observedStatusBeforeAdmit != wire.WorkflowRunStatusRunning {
		t.Fatalf("child status inside admit = %s, want running", observedStatusBeforeAdmit)
	}
	finalChild, err := wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload final child", err)
	if finalChild.Status != wire.WorkflowRunStatusCanceled {
		t.Fatalf("final child status = %s, want canceled", finalChild.Status)
	}
	passes, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, child.ID, entry2)
	testutil.FailErr(t, "child passes", err)
	if len(passes) != 1 {
		t.Fatalf("admission-first child passes = %d, want 1", len(passes))
	}
}

func testChildRunRefusedWhenParentTreeCancelHoldsDB(t *testing.T) {
	f, scanStore, gated, parent, child, def := setupParentChildObligationFixture(t, "child-tree-cancel-first")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	child, err := wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, child.ID)
	testutil.FailErr(t, "GetScaffoldVars child", err)
	entry2 := child.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit child entry2", wfMgr.Store.State.UpdateVars(ctx, child, f.workDir, vars2))

	dbEntered := make(chan struct{})
	dbRelease := make(chan struct{})
	origTrees := wfMgr.Controls.Trees
	wfMgr.Controls.Trees = &recordingTreeCanceler{
		TreeCancellation: origTrees,
		onEnter: func(target *wire.WorkflowRun) {
			if target != nil && target.ID == parent.ID {
				close(dbEntered)
				<-dbRelease
			}
		},
	}
	defer func() { wfMgr.Controls.Trees = origTrees }()

	cancelDone := make(chan error, 1)
	go func() {
		_, cErr := wfMgr.Controls.Cancel(ctx, parent.ID, "parent canceled first")
		cancelDone <- cErr
	}()
	select {
	case <-dbEntered:
	case err := <-cancelDone:
		t.Fatalf("parent Cancel returned before entering DB write: %v", err)
	}

	guardReached := make(chan struct{})
	gated.mu.Lock()
	gated.guardReached = guardReached
	gated.mu.Unlock()

	admitDone := make(chan error, 1)
	go func() {
		admitDone <- wfMgr.Obligations.EnsureOnEnter(ctx, child, entry2, f.workDir, def)
	}()
	select {
	case <-guardReached:
	case err := <-admitDone:
		t.Fatalf("child EnsureOnEnter returned before reaching GuardAdmission: %v", err)
	}

	// Release the held tree cancel; child must wait for it and then be refused as stale.
	close(dbRelease)
	testutil.FailErr(t, "parent Cancel", <-cancelDone)
	testutil.FailErr(t, "child EnsureOnEnter", <-admitDone)

	passes, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, child.ID, entry2)
	testutil.FailErr(t, "child passes", err)
	if len(passes) != 0 {
		t.Fatalf("cancel-first child passes = %d, want 0", len(passes))
	}
}

func testChildRunSerializesWithReplacementStart(t *testing.T) {
	f, scanStore, gated, parent, child, def := setupParentChildObligationFixture(t, "child-replace-sync")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	child, err := wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, child.ID)
	testutil.FailErr(t, "GetScaffoldVars child", err)
	entry2 := child.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit child entry2", wfMgr.Store.State.UpdateVars(ctx, child, f.workDir, vars2))

	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(ev string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	origStarts := wfMgr.Starts.Starts
	wfMgr.Starts.Starts = &recordingStartActivator{
		StartRepository: origStarts,
		onEnter: func(active *wire.WorkflowRun) {
			if active != nil && active.ID == parent.ID {
				recordEvent("replace_db_write_entered")
			}
		},
	}
	defer func() { wfMgr.Starts.Starts = origStarts }()

	var observedStatusBeforeAdmit wire.WorkflowRunStatus
	gated.mu.Lock()
	gated.armedInside = true
	gated.beforeAdmitHook = func(innerCtx context.Context) {
		cur, getErr := wfMgr.Store.Runs.Get(innerCtx, child.ID)
		if getErr == nil && cur != nil {
			observedStatusBeforeAdmit = cur.Status
		}
	}
	gated.afterAdmitHook = func() {
		recordEvent("child_admit_committed")
	}
	gated.mu.Unlock()

	admitDone := make(chan error, 1)
	go func() {
		admitDone <- wfMgr.Obligations.EnsureOnEnter(ctx, child, entry2, f.workDir, def)
	}()
	select {
	case <-gated.insideObserved:
	case err := <-admitDone:
		t.Fatalf("child EnsureOnEnter returned early: %v", err)
	}

	// Replacement workflow start on the same session must enter ActivateStart strictly after child admission commits.
	parentCur, err := wfMgr.Store.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent for replacement", err)
	replaceDone := make(chan error, 1)
	go func() {
		_, rErr := wfMgr.Starts.StartHuman(ctx, parentCur.SessionID, wire.StartWorkflowRunRequest{
			WorkflowID: "child-replace-sync-parent", WorkflowVersion: "1.0.0", Request: "replacement",
			ReplaceRunID: parentCur.ID, ExpectedRevision: parentCur.Revision,
		})
		replaceDone <- rErr
	}()

	close(gated.insideRelease)
	testutil.FailErr(t, "child EnsureOnEnter", <-admitDone)
	testutil.FailErr(t, "replacement StartHuman", <-replaceDone)

	eventsMu.Lock()
	gotEvents := append([]string(nil), events...)
	eventsMu.Unlock()
	if len(gotEvents) != 2 || gotEvents[0] != "child_admit_committed" || gotEvents[1] != "replace_db_write_entered" {
		t.Fatalf("event order = %v, want [child_admit_committed replace_db_write_entered]", gotEvents)
	}
	if observedStatusBeforeAdmit != wire.WorkflowRunStatusRunning {
		t.Fatalf("child status inside admit = %s, want running", observedStatusBeforeAdmit)
	}
	finalChild, err := wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload final child", err)
	if finalChild.Status != wire.WorkflowRunStatusCanceled {
		t.Fatalf("final replaced child status = %s, want canceled", finalChild.Status)
	}
	passes, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, child.ID, entry2)
	testutil.FailErr(t, "child passes", err)
	if len(passes) != 1 {
		t.Fatalf("admission-first replaced child passes = %d, want 1", len(passes))
	}
}

func testChildRunRefusedWhenReplacementHoldsDB(t *testing.T) {
	f, scanStore, gated, parent, child, def := setupParentChildObligationFixture(t, "child-replace-cancel-first")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	child, err := wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, child.ID)
	testutil.FailErr(t, "GetScaffoldVars child", err)
	entry2 := child.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit child entry2", wfMgr.Store.State.UpdateVars(ctx, child, f.workDir, vars2))

	dbEntered := make(chan struct{})
	dbRelease := make(chan struct{})
	origStarts := wfMgr.Starts.Starts
	wfMgr.Starts.Starts = &recordingStartActivator{
		StartRepository: origStarts,
		onEnter: func(active *wire.WorkflowRun) {
			if active != nil && active.ID == parent.ID {
				close(dbEntered)
				<-dbRelease
			}
		},
	}
	defer func() { wfMgr.Starts.Starts = origStarts }()

	parentCur, err := wfMgr.Store.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent for replacement", err)
	replaceDone := make(chan error, 1)
	go func() {
		_, rErr := wfMgr.Starts.StartHuman(ctx, parentCur.SessionID, wire.StartWorkflowRunRequest{
			WorkflowID: "child-replace-cancel-first-parent", WorkflowVersion: "1.0.0", Request: "replacement",
			ReplaceRunID: parentCur.ID, ExpectedRevision: parentCur.Revision,
		})
		replaceDone <- rErr
	}()
	select {
	case <-dbEntered:
	case err := <-replaceDone:
		t.Fatalf("replacement StartHuman returned before entering ActivateStart: %v", err)
	}

	guardReached := make(chan struct{})
	gated.mu.Lock()
	gated.guardReached = guardReached
	gated.mu.Unlock()

	admitDone := make(chan error, 1)
	go func() {
		admitDone <- wfMgr.Obligations.EnsureOnEnter(ctx, child, entry2, f.workDir, def)
	}()
	select {
	case <-guardReached:
	case err := <-admitDone:
		t.Fatalf("child EnsureOnEnter returned before reaching GuardAdmission: %v", err)
	}

	// Release the held replacement start; child must wait for it and then be refused as stale.
	close(dbRelease)
	testutil.FailErr(t, "replacement StartHuman", <-replaceDone)
	testutil.FailErr(t, "child EnsureOnEnter", <-admitDone)

	passes, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, child.ID, entry2)
	testutil.FailErr(t, "child passes", err)
	if len(passes) != 0 {
		t.Fatalf("replacement-first child passes = %d, want 0", len(passes))
	}
}

func testTransientGetScaffoldVarsErrorOnResumedEntry(t *testing.T) {
	f, scanStore, _, _, child, def := setupParentChildObligationFixture(t, "transient-vars")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	child, err := wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload child", err)
	vars1, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, child.ID)
	testutil.FailErr(t, "GetScaffoldVars child", err)
	entry2 := child.Revision + 1
	vars2 := runstate.StampPhaseWake(vars1, runstate.PhaseWakeRecord{
		EntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry2", wfMgr.Store.State.UpdateVars(ctx, child, f.workDir, vars2))

	childCur, err := wfMgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "reload childCur", err)
	entry3 := childCur.Revision + 1
	vars3 := runstate.StampPhaseWake(vars2, runstate.PhaseWakeRecord{
		EntryID: entry3, ObligationEntryID: entry2, Kind: runstate.PhaseWakeReenter, Phase: "verify", PreviousPhase: "verify", WakeOwed: true,
	})
	testutil.FailErr(t, "commit entry3 reusing effective entry2", wfMgr.Store.State.UpdateVars(ctx, childCur, f.workDir, vars3))

	origRuns := wfMgr.Obligations.Runs
	wfMgr.Obligations.Runs = &failOnceScaffoldVarsRepo{
		RunsRepository: origRuns,
		err:            errors.New("transient scaffold vars read failure"),
	}
	defer func() { wfMgr.Obligations.Runs = origRuns }()

	err = wfMgr.Obligations.TriggerOnEnter(ctx, childCur, entry3, f.workDir, def)
	if err == nil {
		t.Fatalf("TriggerOnEnter returned nil on transient GetScaffoldVars error with reused effective entry")
	}
	// Subsequent retry succeeds and admits the pass bound to reused effective entry2.
	testutil.FailErr(t, "TriggerOnEnter retry", wfMgr.Obligations.TriggerOnEnter(ctx, childCur, entry3, f.workDir, def))
	passes, err := scanStore.FullPasses.FullPassesForWorkflowEntry(ctx, childCur.ID, entry2)
	testutil.FailErr(t, "passes after retry", err)
	if len(passes) != 1 {
		t.Fatalf("passes after retry = %d, want 1", len(passes))
	}
}

type notifyGetRunReader struct {
	workflowlifecycle.RunReader
	once    sync.Once
	entered chan struct{}
}

func (r *notifyGetRunReader) Get(ctx context.Context, runID string) (*wire.WorkflowRun, error) {
	r.once.Do(func() { close(r.entered) })
	return r.RunReader.Get(ctx, runID)
}

type notifyGetRunsRepo struct {
	runstate.RunsRepository
	once    sync.Once
	entered chan struct{}
}

func (r *notifyGetRunsRepo) Get(ctx context.Context, runID string) (*wire.WorkflowRun, error) {
	run, err := r.RunsRepository.Get(ctx, runID)
	r.once.Do(func() { close(r.entered) })
	return run, err
}

type notifyCleanupRunReader struct {
	workflowlifecycle.RunReader
	once    sync.Once
	entered chan struct{}
}

func (r *notifyCleanupRunReader) ListBySession(ctx context.Context, sessionID string, limit int, statuses []wire.WorkflowRunStatus) ([]wire.WorkflowRun, error) {
	runs, err := r.RunReader.ListBySession(ctx, sessionID, limit, statuses)
	r.once.Do(func() { close(r.entered) })
	return runs, err
}

func setupSessionLockRevalidationRun(t *testing.T, flowID string) (*routesFixture, *wire.WorkflowRun) {
	t.Helper()
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	registerObligationTestManifest(wfMgr, workflowdef.Manifest{
		ID: flowID, Version: "1.0.0", Name: flowID,
		Phases:   []string{"verify", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "verify", ActivityLabel: "Verify", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, CompleteWhen: "gates_satisfied", Gates: []string{"separate_ready_gate"}, Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	sess, err := f.handler.Topology.Sessions.Chats.CreateForProject(ctx, f.project.ID, wire.SessionPostureBuild)
	testutil.FailErr(t, "CreateForProject", err)
	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID:      flowID,
		WorkflowVersion: "1.0.0",
		Request:         "initial",
	})
	testutil.FailErr(t, "StartHuman initial", err)
	reloaded, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload initial run", err)
	return f, reloaded
}

func TestSessionLockRevalidationForReplacementAndCancel(t *testing.T) {
	t.Parallel()
	t.Run("replacement_start_refuses_different_active_run_started_while_waiting", testSessionLockReplacementRefusesDifferentActive)
	t.Run("replacement_start_succeeds_without_expected_revision_when_revision_moves", testSessionLockReplacementSucceedsWithoutExpectedRev)
	t.Run("replacement_start_refuses_stale_expected_revision_when_revision_moves", testSessionLockReplacementRefusesStaleExpectedRev)
	t.Run("cancel_refuses_stale_expected_revision_when_revision_moves", testSessionLockCancelRefusesStaleExpectedRev)
}

func testSessionLockReplacementRefusesDifferentActive(t *testing.T) {
	f, run1 := setupSessionLockRevalidationRun(t, "replace-different-active")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	cleanupEntered := make(chan struct{})
	origCleanupRuns := wfMgr.Starts.Cleanup.Runs
	wfMgr.Starts.Cleanup.Runs = &notifyCleanupRunReader{
		RunReader: origCleanupRuns,
		entered:   cleanupEntered,
	}
	defer func() { wfMgr.Starts.Cleanup.Runs = origCleanupRuns }()

	unlock := wfMgr.Controls.Vars.LockSessionOnce(run1.SessionID)
	defer unlock()

	startDone := make(chan error, 1)
	go func() {
		_, sErr := wfMgr.Starts.StartHuman(ctx, run1.SessionID, wire.StartWorkflowRunRequest{
			WorkflowID:      "replace-different-active",
			WorkflowVersion: "1.0.0",
			Request:         "replacement-attempt",
		})
		startDone <- sErr
	}()

	select {
	case <-cleanupEntered:
	case err := <-startDone:
		t.Fatalf("Start returned before reaching session lock: %v", err)
	}

	// While holding the session lock, end run1 and activate a different run2.
	_, err := wfMgr.Controls.Trees.CancelActiveTree(ctx, run1, "run1 ended", "", nil)
	testutil.FailErr(t, "CancelActiveTree run1", err)

	now := time.Now().UTC()
	run2 := &wire.WorkflowRun{
		ID:              "wf-run-second-active",
		SessionID:       run1.SessionID,
		WorkflowID:      "replace-different-active",
		WorkflowVersion: "1.0.0",
		Status:          wire.WorkflowRunStatusRunning,
		CurrentPhase:    "verify",
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	_, err = wfMgr.Starts.Starts.ActivateStart(ctx, "op-run2", "digest-run2", nil, run2, runstate.StartMutation{
		ProjectDir: f.workDir,
		Vars:       map[string]any{},
	})
	testutil.FailErr(t, "ActivateStart run2", err)

	// Release the session lock: the waiting replacement start must be refused and run2 must stay active.
	unlock()
	startErr := <-startDone
	if !errors.Is(startErr, runstate.ErrRevisionConflict) {
		t.Fatalf("replacement Start err = %v, want ErrRevisionConflict", startErr)
	}

	active, err := wfMgr.Store.Runs.ActiveBySession(ctx, run1.SessionID)
	testutil.FailErr(t, "ActiveBySession", err)
	if active == nil || active.ID != run2.ID || active.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("active run = %+v, want %s running", active, run2.ID)
	}
}

func testSessionLockReplacementSucceedsWithoutExpectedRev(t *testing.T) {
	f, run1 := setupSessionLockRevalidationRun(t, "replace-rev-moved-ok")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	cleanupEntered := make(chan struct{})
	origCleanupRuns := wfMgr.Starts.Cleanup.Runs
	wfMgr.Starts.Cleanup.Runs = &notifyCleanupRunReader{
		RunReader: origCleanupRuns,
		entered:   cleanupEntered,
	}
	defer func() { wfMgr.Starts.Cleanup.Runs = origCleanupRuns }()

	unlock := wfMgr.Controls.Vars.LockSessionOnce(run1.SessionID)
	defer unlock()

	type startResult struct {
		run *wire.WorkflowRun
		err error
	}
	startDone := make(chan startResult, 1)
	go func() {
		r, sErr := wfMgr.Starts.StartHuman(ctx, run1.SessionID, wire.StartWorkflowRunRequest{
			WorkflowID:      "replace-rev-moved-ok",
			WorkflowVersion: "1.0.0",
			Request:         "replacement-no-expected-rev",
		})
		startDone <- startResult{run: r, err: sErr}
	}()

	select {
	case <-cleanupEntered:
	case res := <-startDone:
		t.Fatalf("Start returned before reaching session lock: %v", res.err)
	}

	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run1.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars["moved"] = true
	testutil.FailErr(t, "bump run1 revision", wfMgr.Store.State.UpdateVars(ctx, run1, f.workDir, vars))

	unlock()
	res := <-startDone
	testutil.FailErr(t, "replacement Start without expected revision", res.err)
	if res.run == nil || res.run.ID == run1.ID {
		t.Fatalf("replacement run = %+v, want new run distinct from %s", res.run, run1.ID)
	}
	oldRun, err := wfMgr.Store.Runs.Get(ctx, run1.ID)
	testutil.FailErr(t, "reload run1", err)
	if oldRun.Status != wire.WorkflowRunStatusCanceled {
		t.Fatalf("old run status = %s, want canceled", oldRun.Status)
	}
}

func testSessionLockReplacementRefusesStaleExpectedRev(t *testing.T) {
	f, run1 := setupSessionLockRevalidationRun(t, "replace-rev-moved-stale")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	cleanupEntered := make(chan struct{})
	origCleanupRuns := wfMgr.Starts.Cleanup.Runs
	wfMgr.Starts.Cleanup.Runs = &notifyCleanupRunReader{
		RunReader: origCleanupRuns,
		entered:   cleanupEntered,
	}
	defer func() { wfMgr.Starts.Cleanup.Runs = origCleanupRuns }()

	unlock := wfMgr.Controls.Vars.LockSessionOnce(run1.SessionID)
	defer unlock()

	startDone := make(chan error, 1)
	go func() {
		_, sErr := wfMgr.Starts.StartHuman(ctx, run1.SessionID, wire.StartWorkflowRunRequest{
			WorkflowID:       "replace-rev-moved-stale",
			WorkflowVersion:  "1.0.0",
			Request:          "replacement-stale-expected-rev",
			ReplaceRunID:     run1.ID,
			ExpectedRevision: run1.Revision,
		})
		startDone <- sErr
	}()

	select {
	case <-cleanupEntered:
	case err := <-startDone:
		t.Fatalf("StartHuman returned before reaching session lock: %v", err)
	}

	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run1.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars["moved"] = true
	testutil.FailErr(t, "bump run1 revision", wfMgr.Store.State.UpdateVars(ctx, run1, f.workDir, vars))

	unlock()
	startErr := <-startDone
	if !errors.Is(startErr, runstate.ErrRevisionConflict) {
		t.Fatalf("replacement StartHuman err = %v, want ErrRevisionConflict", startErr)
	}
	cur, err := wfMgr.Store.Runs.Get(ctx, run1.ID)
	testutil.FailErr(t, "reload run1", err)
	if cur.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("run1 status = %s, want running", cur.Status)
	}
}

func testSessionLockCancelRefusesStaleExpectedRev(t *testing.T) {
	f, run1 := setupSessionLockRevalidationRun(t, "cancel-rev-moved-stale")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	cleanupEntered := make(chan struct{})
	origCleanupRuns := wfMgr.Controls.Cleanup.Runs
	wfMgr.Controls.Cleanup.Runs = &notifyCleanupRunReader{
		RunReader: origCleanupRuns,
		entered:   cleanupEntered,
	}
	defer func() { wfMgr.Controls.Cleanup.Runs = origCleanupRuns }()

	unlock := wfMgr.Controls.Vars.LockSessionOnce(run1.SessionID)
	defer unlock()

	cancelDone := make(chan error, 1)
	go func() {
		_, cErr := wfMgr.Controls.Cancel(runstate.WithExpectedRevision(ctx, run1.Revision), run1.ID, "")
		cancelDone <- cErr
	}()

	select {
	case <-cleanupEntered:
	case err := <-cancelDone:
		t.Fatalf("Cancel returned before reaching session lock: %v", err)
	}

	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run1.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars["moved"] = true
	testutil.FailErr(t, "bump run1 revision", wfMgr.Store.State.UpdateVars(ctx, run1, f.workDir, vars))

	unlock()
	cancelErr := <-cancelDone
	if !errors.Is(cancelErr, runstate.ErrRevisionConflict) {
		t.Fatalf("Cancel err = %v, want ErrRevisionConflict", cancelErr)
	}
	cur, err := wfMgr.Store.Runs.Get(ctx, run1.ID)
	testutil.FailErr(t, "reload run1", err)
	if cur.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("run1 status = %s, want running", cur.Status)
	}
}
