package workers

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/decisiontest"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestUpgradedPendingWriteChangesCanBeDecidedAndStartDependents starts from a
// released 1.0.x store containing:
//   - a finished write worker with merge_status = 'pending' and a held dependent,
//   - a second finished write worker with merge_status = 'pending' to reject,
//   - a write worker still running at the upgrade that finishes with a legacy workspace.
//
// After db.UpgradeStaged, the view, summary, workerops, DeriveResult, and
// the parent reading must agree that each pending round has open changes,
// promote_overlay and reject_overlay must succeed, the dependent must start,
// and the still-open 1.0.x round must end the same way.
func TestUpgradedPendingWriteChangesCanBeDecidedAndStartDependents(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	primaryDir := t.TempDir()
	testutil.FailErr(t, "write base app.txt", os.WriteFile(filepath.Join(primaryDir, "app.txt"), []byte("base\n"), 0o644))
	testutil.FailErr(t, "write base other.txt", os.WriteFile(filepath.Join(primaryDir, "other.txt"), []byte("base-other\n"), 0o644))
	testutil.FailErr(t, "write base open.txt", os.WriteFile(filepath.Join(primaryDir, "open.txt"), []byte("base-open\n"), 0o644))

	corpusPath := filepath.Join(configlayout.FindModuleRoot(), "testdata", "upgrade-corpus", "1.0.1", "store.db")
	rawCorpus, err := os.ReadFile(corpusPath)
	testutil.FailErr(t, "read 1.0.1 corpus", err)
	dbPath := filepath.Join(dataDir, "store.db")
	testutil.FailErr(t, "write store copy", os.WriteFile(dbPath, rawCorpus, 0o600))

	src, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open released store", err)
	var projectID, ownerID string
	testutil.FailErr(t, "read project", src.QueryRowContext(ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projectID))
	testutil.FailErr(t, "read owner", src.QueryRowContext(ctx, `SELECT id FROM people LIMIT 1`).Scan(&ownerID))

	const (
		t1     = "2026-10-01T10:00:00Z"
		t2     = "2026-10-01T10:05:00Z"
		rootID = "root-upgraded-primary"
	)
	execSrc := func(label, query string, args ...any) {
		t.Helper()
		_, err := src.ExecContext(ctx, query, args...)
		testutil.FailErr(t, label, err)
	}
	execSrc("insert primary root", `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES (?, ?, ?, 'primary', 0, ?, 'attached')`, rootID, projectID, primaryDir, t1)
	insertSession := func(id string, parent any) {
		execSrc("insert session "+id, `INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, created_at, activity_at, updated_at)
			VALUES (?, ?, ?, 'build', ?, ?, ?, ?)`, id, projectID, ownerID, parent, t1, t1, t1)
	}
	insertSession("parent-up", nil)
	insertSession("child-promote", "parent-up")
	insertSession("child-reject", "parent-up")
	insertSession("child-open", "parent-up")

	insertJob := func(id string, child any, status, scopeJSON string, completed, merge, relpath, claimTok, claimedBy, resultJSON any, attempt int) {
		execSrc("insert job "+id, `INSERT INTO worker_jobs (
			id, project_id, workspace_root_id, workspace_path, parent_session_id, child_session_id,
			agent_type, status, prompt, brief, scope_json, result_json, created_at, completed_at, merge_status,
			workspace_relpath, claim_token, claimed_by, attempt
		) VALUES (?, ?, ?, ?, 'parent-up', ?, 'implementer', ?, 'prompt', 'brief', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, projectID, rootID, primaryDir, child, status, scopeJSON, resultJSON, t1, completed, merge, relpath, claimTok, claimedBy, attempt)
	}
	const completeJSON = `{"status":"complete","summary":"done","completion_report":{"leg_status":"complete"}}`
	insertJob("j-promote", "child-promote", "complete", `{"mode":"write"}`, t1, "pending", "worker-branches/j-promote", nil, nil, completeJSON, 1)
	execSrc("insert r-promote", `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('r-promote', 'j-promote', 'complete', ?)`, t1)

	insertJob("j-dep", nil, "pending", `{"mode":"read"}`, nil, nil, nil, nil, nil, nil, 0)
	execSrc("insert dep prereq", `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('j-dep', 'j-promote')`)

	insertJob("j-reject", "child-reject", "complete", `{"mode":"write"}`, t1, "pending", "worker-branches/j-reject", nil, nil, completeJSON, 1)
	execSrc("insert r-reject", `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('r-reject', 'j-reject', 'complete', ?)`, t1)

	insertJob("j-open", "child-open", "running", `{"mode":"write"}`, nil, nil, "worker-branches/j-open", "tok-open", "legacy-poller", nil, 1)
	execSrc("insert att-open", `INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, claimed_by, status, started_at) VALUES ('att-open', 'j-open', 1, 'tok-open', 'legacy-poller', 'running', ?)`, t1)
	testutil.FailErr(t, "close released store", src.Close())

	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(ctx, dbPath))

	store := testdbfixture.OpenPath(t, dbPath)

	// Materialize the three legacy copied branches and their baselines on disk.
	materializeLegacyBranch := func(jobID, editedFile, content string) string {
		t.Helper()
		branch := filepath.Join(dataDir, "worker-branches", jobID)
		testutil.FailErr(t, "mkdir branch "+jobID, os.MkdirAll(branch, 0o755))
		for _, name := range []string{"app.txt", "other.txt", "open.txt"} {
			raw, err := os.ReadFile(filepath.Join(primaryDir, name))
			testutil.FailErr(t, "read primary "+name, err)
			testutil.FailErr(t, "copy "+name, os.WriteFile(filepath.Join(branch, name), raw, 0o644))
		}
		testutil.FailErr(t, "edit "+editedFile, os.WriteFile(filepath.Join(branch, editedFile), []byte(content), 0o644))
		_ = testbaseline.Durable(t, rootID, store, jobID, primaryDir)
		testbaseline.RecordBranch(t, rootID, primaryDir, branch)
		var baselineID string
		testutil.FailErr(t, "lookup baseline "+jobID, store.QueryRowContext(ctx, `SELECT id FROM worker_baselines WHERE job_id = ?`, jobID).Scan(&baselineID))
		_, err := store.ExecContext(ctx, `UPDATE worker_jobs SET workspace_baseline_id = ? WHERE id = ?`, baselineID, jobID)
		testutil.FailErr(t, "attach baseline "+jobID, err)
		return branch
	}
	materializeLegacyBranch("j-promote", "app.txt", "from-1.0.x\n")
	materializeLegacyBranch("j-reject", "other.txt", "rejected-1.0.x\n")
	openBranch := materializeLegacyBranch("j-open", "open.txt", "from-open-1.0.x\n")

	svcs := worker.NewSQLServices(store, 8)
	recoveryRoot := enginepaths.WorkerRecoveryRootUnder(dataDir)
	ckptStore, err := checkpoint.NewStore(filepath.Join(recoveryRoot, "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	recoveryCoord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir:         filepath.Join(recoveryRoot, "state"),
		CheckpointStore: ckptStore,
	})
	testutil.FailErr(t, "open recovery coordinator", err)
	manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithRecovery(recoveryCoord)
	t.Cleanup(manager.CloseRecovery)
	svcs.Queue.Branches.SetWorkerWorkspaceManager(manager)
	svcs.Queue.Branches.SetBaselineStore(
		workspacebaseline.New(store, sourceblob.New(filepath.Join(dataDir, "source-content")), filepath.Join(dataDir, "worker-baselines")),
	)
	records := workerrecords.New(store)
	decisions := sessiondecisions.NewSQL(store)
	ops := &workerops.Service{Coordination: admissiontest.Allow(),
		Reader:           workerops.Reader{Records: records, Jobs: svcs.Tasks, Decisions: decisions},
		Agents:           prompts.AgentMutationCapable,
		ResumeReadyWaits: func(context.Context) (int, error) { return 0, nil },
	}
	merge := &worker.MergeService{
		Queue:     svcs.Tasks,
		Branches:  svcs.Queue.Branches,
		Store:     svcs.Promotions,
		Workspace: manager,
		Names:     records,
		DataDir:   dataDir,
	}
	decider := decisiontest.Host{DB: store, Merge: merge, Results: ops}
	coord := workerrecords.Actor{SessionID: "parent-up", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-up"}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "parent-up", ProjectID: projectID, ToolCallID: "decide"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	workerIDForJob := func(jobID string) string {
		t.Helper()
		var wid string
		testutil.FailErr(t, "lookup worker for "+jobID, store.QueryRowContext(ctx, `SELECT worker_id FROM worker_rounds WHERE job_id = ?`, jobID).Scan(&wid))
		return wid
	}
	assertParent := func(label, wid, jobID string, pending bool) {
		t.Helper()
		reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
			ProjectID: projectID, CoordinatorSessionID: "parent-up", WorkerEnabled: true, Ledger: svcs.Tasks,
			Facts: workeroutcomes.WorkerFactsPort{Records: records, Decisions: decisions},
		})
		testutil.FailErr(t, label+" read parent", err)
		for _, w := range reading.Workers {
			if w.Key.WorkerID == wid {
				if (w.Overlay == workeroutcomes.OverlayPending) != pending || slices.Contains(w.PendingOverlayJobs, jobID) != pending {
					t.Fatalf("%s: overlay=%s jobs=%v, want pending=%t for %s", label, w.Overlay, w.PendingOverlayJobs, pending, jobID)
				}
				return
			}
		}
		t.Fatalf("%s: parent missing worker %s", label, wid)
	}

	assertPendingEverywhere := func(label, jobID, resultID string) {
		t.Helper()
		wid := workerIDForJob(jobID)
		summary, err := records.ReadStateSummary(ctx, coord, wid)
		testutil.FailErr(t, label+" ReadStateSummary", err)
		if !summary.HasOpenChanges {
			t.Fatalf("%s: ReadStateSummary.HasOpenChanges = false, want true", label)
		}
		w, err := records.Worker(ctx, coord, wid)
		testutil.FailErr(t, label+" Worker", err)
		snap, err := ops.Reader.Read(ctx, coord, w)
		testutil.FailErr(t, label+" Reader.Read", err)
		if !snap.Facts.OpenChanges || snap.View.State != api.WorkerStateDelivered {
			t.Fatalf("%s: Read facts.OpenChanges=%t view=%+v, want delivered with OpenChanges=true", label, snap.Facts.OpenChanges, snap.View)
		}
		if lc, ok := snap.LatestChanged(); !ok || lc.ResultID != resultID {
			t.Fatalf("%s: snap.LatestChanged() = (%+v, %t), want result %s", label, lc, ok, resultID)
		}
		bounded, err := ops.Reader.ReadBounded(ctx, coord, w, 0)
		testutil.FailErr(t, label+" Reader.ReadBounded", err)
		if !bounded.Facts.OpenChanges || bounded.View.State != api.WorkerStateDelivered {
			t.Fatalf("%s: ReadBounded facts.OpenChanges=%t view=%+v, want delivered", label, bounded.Facts.OpenChanges, bounded.View)
		}
		admitted, err := ops.Reader.ResultOps(ctx, snap, resultID)
		testutil.FailErr(t, label+" ResultOps", err)
		for _, want := range []workerstate.Operation{workerstate.OpPreview, workerstate.OpPromote, workerstate.OpReject, workerstate.OpShelve} {
			if !slices.Contains(admitted, want) {
				t.Fatalf("%s: ResultOps=%v missing %s", label, admitted, want)
			}
		}
		if slices.Contains(admitted, workerstate.OpReview) {
			t.Fatalf("%s: ResultOps=%v unexpectedly admits OpReview without checkpoint", label, admitted)
		}
		assertParent(label, wid, jobID, true)
	}

	assertClearedEverywhere := func(label, jobID, wantState string) {
		t.Helper()
		wid := workerIDForJob(jobID)
		var hasUnlanded int
		var latestState string
		testutil.FailErr(t, label+" view", store.QueryRowContext(ctx,
			`SELECT has_unlanded_changes, latest_changed_state FROM worker_assignment_state WHERE worker_id = ?`, wid).Scan(&hasUnlanded, &latestState))
		if hasUnlanded != 0 || latestState != wantState {
			t.Fatalf("%s: worker_assignment_state = (unlanded=%d, latest=%q), want (0, %q)", label, hasUnlanded, latestState, wantState)
		}
		summary, err := records.ReadStateSummary(ctx, coord, wid)
		testutil.FailErr(t, label+" ReadStateSummary", err)
		if summary.HasOpenChanges || summary.HasShelvedChanges {
			t.Fatalf("%s: ReadStateSummary open=%t shelved=%t, want both false", label, summary.HasOpenChanges, summary.HasShelvedChanges)
		}
		assertParent(label, wid, jobID, false)
	}

	// 1. Both upgraded pending 1.0.x jobs must report open changes across every reader.
	assertPendingEverywhere("upgraded pending j-promote", "j-promote", "r-promote")
	assertPendingEverywhere("upgraded pending j-reject", "j-reject", "r-reject")

	// Dependent j-dep must stay held while j-promote is still pending.
	if claimed, err := svcs.Queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID: projectID, ClaimedBy: "poller", ExecutionTarget: api.ExecutionTargetLocal,
	}); !errors.Is(err, worker.ErrNoPendingJobs) {
		t.Fatalf("ClaimNext while held: claimed=%+v err=%v, want ErrNoPendingJobs", claimed, err)
	}

	// 2. Promote r-promote through the coordinator tool; file lands and dependent j-dep starts.
	tctx.Identity.ToolCallID = uuid.NewString()
	_, err = decider.Decide(t, tctx, recordrelations.Landings, map[string]any{"overlay_id": "r-promote"})
	testutil.FailErr(t, "promote_overlay r-promote", err)
	assertClearedEverywhere("after promote j-promote", "j-promote", "landed")

	gotApp, err := os.ReadFile(filepath.Join(primaryDir, "app.txt"))
	testutil.FailErr(t, "read landed app.txt", err)
	if string(gotApp) != "from-1.0.x\n" {
		t.Fatalf("landed app.txt = %q, want %q", gotApp, "from-1.0.x\n")
	}
	claimedDep, err := svcs.Queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID: projectID, ClaimedBy: "poller", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext after promote", err)
	if claimedDep == nil || claimedDep.ID != "j-dep" {
		t.Fatalf("claimed after promote = %+v, want j-dep", claimedDep)
	}

	// 3. Shelve r-reject through workerops, confirm view and summary agree on shelved,
	// then reject through the coordinator tool; file is untouched and open changes clear.
	_, err = ops.Shelve(ctx, coord, workerrecords.Op{ID: "shelve-r-reject"}, "r-reject", "defer for review")
	testutil.FailErr(t, "Shelve r-reject", err)
	{
		wid := workerIDForJob("j-reject")
		var hasUnlanded int
		var latestState string
		testutil.FailErr(t, "shelved view", store.QueryRowContext(ctx,
			`SELECT has_unlanded_changes, latest_changed_state FROM worker_assignment_state WHERE worker_id = ?`, wid).Scan(&hasUnlanded, &latestState))
		if hasUnlanded != 1 || latestState != "shelved" {
			t.Fatalf("shelved j-reject: worker_assignment_state = (unlanded=%d, latest=%q), want (1, shelved)", hasUnlanded, latestState)
		}
		summary, err := records.ReadStateSummary(ctx, coord, wid)
		testutil.FailErr(t, "shelved ReadStateSummary", err)
		if summary.HasOpenChanges || !summary.HasShelvedChanges {
			t.Fatalf("shelved j-reject: ReadStateSummary open=%t shelved=%t, want (false, true)", summary.HasOpenChanges, summary.HasShelvedChanges)
		}
	}
	tctx.Identity.ToolCallID = uuid.NewString()
	_, err = decider.Decide(t, tctx, recordrelations.Rejections, map[string]any{"overlay_id": "r-reject", "reason": "not needed"})
	testutil.FailErr(t, "reject_overlay r-reject", err)
	assertClearedEverywhere("after reject j-reject", "j-reject", "rejected")
	gotOther, err := os.ReadFile(filepath.Join(primaryDir, "other.txt"))
	testutil.FailErr(t, "read untouched other.txt", err)
	if string(gotOther) != "base-other\n" {
		t.Fatalf("other.txt = %q after reject, want %q", gotOther, "base-other\n")
	}

	// 4. A 1.0.x write round still open at the upgrade finishes with a legacy workspace
	// (no checkpoint, merge_status = 'pending') and can be decided the exact same way.
	openTask, ok := svcs.Tasks.Get("j-open")
	if !ok || openTask == nil {
		t.Fatal("j-open not found after upgrade")
	}
	openTask.WorkspaceRoot = openBranch
	completed, err := svcs.Queue.Complete(ctx, openTask, api.WorkerResult{
		Status:           string(api.WorkerStatusComplete),
		Summary:          "finished after upgrade",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
	})
	testutil.FailErr(t, "Complete j-open", err)
	if !completed {
		t.Fatal("Complete j-open returned false")
	}
	var openResultID string
	testutil.FailErr(t, "lookup j-open result", store.QueryRowContext(ctx, `SELECT id FROM worker_results WHERE worker_job_id = 'j-open'`).Scan(&openResultID))
	assertPendingEverywhere("still-open 1.0.x round j-open", "j-open", openResultID)

	tctx.Identity.ToolCallID = uuid.NewString()
	_, err = decider.Decide(t, tctx, recordrelations.Landings, map[string]any{"overlay_id": openResultID})
	testutil.FailErr(t, "promote_overlay j-open", err)
	gotOpen, err := os.ReadFile(filepath.Join(primaryDir, "open.txt"))
	testutil.FailErr(t, "read landed open.txt", err)
	if string(gotOpen) != "from-open-1.0.x\n" {
		t.Fatalf("landed open.txt = %q, want %q", gotOpen, "from-open-1.0.x\n")
	}
}
