package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// overlayOutsideDiff independently computes changed relative paths between baselineDir and branchDir
// without calling any product diff code.
func overlayOutsideDiff(t *testing.T, baselineDir, branchDir string) []string {
	t.Helper()
	readTree := func(root string) map[string]string {
		out := map[string]string{}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == ".lycaon" || name == ".paintedwolf" || name == ".meta" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(raw)
			out[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
			return nil
		})
		testutil.FailErr(t, "overlayOutsideDiff walk "+root, err)
		return out
	}
	before := readTree(baselineDir)
	after := readTree(branchDir)
	seen := map[string]struct{}{}
	for p, h := range before {
		if after[p] != h {
			seen[p] = struct{}{}
		}
	}
	for p, h := range after {
		if before[p] != h {
			seen[p] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

type overlayStaticScanHook struct {
	planID string
}

func (h overlayStaticScanHook) PrepareOverlayPromotion(_ context.Context, task api.WorkerTask, appliedPaths, deletedPaths []string) (obligation.Plan, error) {
	return obligation.Plan{
		ID:                   h.planID,
		WorkerJobID:          task.ID,
		CanonicalPath:        task.WorkspacePath,
		SessionID:            task.ParentSessionID,
		ChangedPaths:         append([]string(nil), appliedPaths...),
		DeletedPaths:         append([]string(nil), deletedPaths...),
		Required:             true,
		PathScoped:           true,
		ScanID:               "scan-" + h.planID,
		AssessmentID:         "assess-" + h.planID,
		ScannerID:            "overlay-scanner",
		ExecutionManifest:    api.ScanExecutionManifest{DefinitionFingerprint: "overlay-def-fp"},
		ExecutionFingerprint: "overlay-exec-fp",
		FingerprintScheme:    "v1",
	}, nil
}

func (overlayStaticScanHook) PublishObligation(context.Context, obligation.Plan) error { return nil }

type overlayPendingSessionLister struct {
	merge *MergeService
	queue *SQLQueue
	ids   []string
}

func (l overlayPendingSessionLister) pending(sessionID string) []api.WorkerTask {
	var out []api.WorkerTask
	for _, id := range l.ids {
		task, ok := l.queue.reads.Get(id)
		if !ok || task == nil {
			continue
		}
		if strings.TrimSpace(task.ParentSessionID) != strings.TrimSpace(sessionID) {
			continue
		}
		if task.MergeStatus == api.WorkerMergeStatusPending {
			out = append(out, *task)
		}
	}
	return out
}

func (l overlayPendingSessionLister) OpenResults(ctx context.Context, _, sessionID, skip string) ([]overlayplan.LatestResult, error) {
	var results []overlayplan.LatestResult
	for _, task := range l.pending(sessionID) {
		if task.ID == skip {
			continue
		}
		result := overlayplan.LatestResult{Handle: task.ID, Jobs: []api.WorkerTask{task}}
		if l.merge != nil && l.merge.Names != nil {
			name, _, err := l.merge.Names.NamesByJob(ctx, task.ID)
			if err != nil {
				return nil, err
			}
			result.Worker, result.Handle = name.Worker, name.Handle
		}
		results = append(results, result)
	}
	return results, nil
}

// =============================================================================

// Changed-path proof, grounding, and baseline enforcement
// =============================================================================

// Host changed-path proof equals independent outside diff across create, edit,
// rename, delete, gitignored, and binary files regardless of what the worker reports;
// empty/read-only leg reports no changed paths; absent/unreadable baseline blocks promotion.
func TestChangedPathProofMatchesOutsideDiffAcrossMutations(t *testing.T) {
	ctx := t.Context()
	initial := map[string][]byte{
		".gitignore":    []byte("ignored.log\n"),
		"keep.go":       []byte("package p\nconst Keep = 1\n"),
		"edit.go":       []byte("package p\nconst Edit = 1\n"),
		"rename_old.go": []byte("package p\nconst Renamed = 1\n"),
		"delete.go":     []byte("package p\nconst Gone = 1\n"),
	}
	f := overlayNewSQLFixture(t, initial)
	baselineMirror := t.TempDir()
	overlayWriteFiles(t, baselineMirror, initial)

	branch, _ := f.seedPendingWorker(
		t, "overlay-proof",
		[]string{"."},
		map[string][]byte{
			"edit.go":       []byte("package p\nconst Edit = 2\n"),
			"added.go":      []byte("package p\nconst Added = 1\n"),
			"ignored.log":   []byte("ignored runtime output\n"),
			"opaque.bin":    {0x89, 0x50, 0x4e, 0x47, 0x00, 0xde, 0xad, 0xbe, 0xef},
			"rename_new.go": []byte("package p\nconst Renamed = 1\n"),
		},
		[]string{"rename_old.go", "delete.go"},
	)

	task, ok := f.svcs.Queue.reads.Get("overlay-proof")
	if !ok {
		t.Fatal("missing overlay-proof")
	}

	// Independent outside diff of branch against starting baseline.
	wantPaths := overlayOutsideDiff(t, baselineMirror, branch)
	expectedSet := []string{"added.go", "delete.go", "edit.go", "ignored.log", "opaque.bin", "rename_new.go", "rename_old.go"}
	if !reflect.DeepEqual(wantPaths, expectedSet) {
		t.Fatalf("outside diff = %v, want %v", wantPaths, expectedSet)
	}

	// Worker's report lies: adds phantom path, omits added.go & ignored.log, renames edit.go.
	lyingDeps := ChangeReportDeps{
		Messages: func(context.Context, string) ([]api.Message, error) {
			return []api.Message{{
				Role: api.MessageRoleTool,
				ToolResult: &api.ToolResult{
					Tool:    "complete_leg",
					Outcome: api.ToolResultOutcomeCompleted,
					ToolArgs: map[string]any{
						"leg_status":    "complete",
						"brief":         "claimed only wrong.go and phantom.go",
						"changed_paths": []string{"phantom.go", "wrong.go"},
					},
				},
			}}, nil
		},
	}

	// Host-observed changed paths must match the independent outside diff verbatim.
	inspected, err := session.InspectOverlayChanges(ctx, task, nil, "")
	testutil.FailErr(t, "InspectOverlayChanges", err)
	sort.Strings(inspected)
	if !reflect.DeepEqual(inspected, wantPaths) {
		t.Fatalf("InspectOverlayChanges = %v, want outside diff %v", inspected, wantPaths)
	}

	report := BuildChangeReport(ctx, *task, lyingDeps)
	if report.Changed == nil || report.Changed.Deleted != 2 || report.Changed.Files != len(wantPaths) {
		t.Errorf("baseline change accounting: %+v", report.Changed)
	}
	gotReport := append([]string(nil), report.ChangedPaths...)
	sort.Strings(gotReport)
	if !report.WorkspaceDirty || !reflect.DeepEqual(gotReport, wantPaths) {
		t.Fatalf("BuildChangeReport = (dirty=%v, paths=%v), want (true, %v)", report.WorkspaceDirty, gotReport, wantPaths)
	}

	// Read-only / empty no-op leg has zero changed paths and is not dirty.
	_, err = f.svcs.Queue.Enqueue(ctx, api.WorkerTask{
		ID: "overlay-readonly", ParentSessionID: f.parent, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: f.primary, AgentType: "repo-researcher", Prompt: "read only", Brief: "read only",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue readonly", err)
	roTask, ok := f.svcs.Queue.reads.Get("overlay-readonly")
	if !ok {
		t.Fatal("missing readonly task")
	}
	roReport := BuildChangeReport(ctx, *roTask, ChangeReportDeps{})
	if roReport.WorkspaceDirty || len(roReport.ChangedPaths) != 0 {
		t.Fatalf("read-only change report = %+v, want clean/empty", roReport)
	}

	// Absent or unreadable baseline blocks automatic promotion and keeps the work open.
	beforeHash := overlayHashTree(t, f.primary)
	missingBaselineTask := *task
	missingBaselineTask.WorkspaceBaselinePath = ""
	if _, err := AssessPromotePaths3Way(ctx, f.merge, ChatResults{SessionID: f.parent}, &missingBaselineTask, []string{"edit.go"}); err == nil {
		t.Fatal("AssessPromotePaths3Way accepted absent baseline")
	}

	corruptBaseline := filepath.Join(t.TempDir(), "corrupt-baseline.db")
	testutil.FailErr(t, "write corrupt baseline", os.WriteFile(corruptBaseline, []byte("not-a-sqlite-manifest"), 0o600))
	unreadableBaselineTask := *task
	unreadableBaselineTask.WorkspaceBaselinePath = corruptBaseline
	if _, err := AssessPromotePaths3Way(ctx, f.merge, ChatResults{SessionID: f.parent}, &unreadableBaselineTask, []string{"edit.go"}); err == nil {
		t.Fatal("AssessPromotePaths3Way accepted unreadable baseline")
	}
	// Work remains pending and primary tree is untouched.
	stillPending, ok := f.svcs.Queue.reads.Get("overlay-proof")
	if !ok || stillPending.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("task status after blocked baseline = %+v, want pending", stillPending)
	}
	if got := overlayHashTree(t, f.primary); got != beforeHash {
		t.Fatalf("primary tree changed while baseline was unreadable: %s != %s", got, beforeHash)
	}
}

// Overlay grounding — promoted changes land atomically into worker_results,
// landed_changes, and source_versions with exact SHA-256 parity against disk; out-of-scope
// explicit promotion path is rejected without mutating the primary tree.
func TestOverlayGroundingSourceVersionsSHA256AndScopeRejection(t *testing.T) {
	ctx := t.Context()
	f := overlayNewSQLFixture(t, map[string][]byte{
		"allowed.go": []byte("package p\nconst V = 1\n"),
		"outside.go": []byte("package p\nconst Out = 1\n"),
	})
	ledger := sourceledger.New(f.sqlDB, filepath.Join(f.dataDir, "source-content"), sourceledger.Timing{})
	f.merge.SourceLedger = ledger
	f.merge.Scans = overlayStaticScanHook{planID: "overlay-lc-w02"}

	f.seedPendingWorker(
		t, "overlay-grounding",
		[]string{"allowed.go", "created.go"},
		map[string][]byte{
			"allowed.go": []byte("package p\nconst V = 2\n"),
			"created.go": []byte("package p\nconst Created = true\n"),
		},
		nil,
	)

	// Unlisted and traversal paths outside the overlay must be refused and leave primary untouched.
	beforeHash := overlayHashTree(t, f.primary)
	for _, badPath := range []string{"outside.go", "../escape.go"} {
		if _, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-grounding", "summary", []string{badPath}); err == nil {
			t.Fatalf("PreviewForSession accepted out-of-overlay path %q", badPath)
		}
	}
	if got := overlayHashTree(t, f.primary); got != beforeHash {
		t.Fatalf("primary tree changed on out-of-overlay preview: %s != %s", got, beforeHash)
	}

	// Promote in-scope paths and verify worker_results, landed_changes, and source_versions SHA-256 parity.
	out, err := f.merge.PromoteOverlay(ctx, f.parent, "overlay-grounding", api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %q, want merged", out.Status)
	}

	// Verify landed_changes row committed for the worker job.
	var landedID string
	testutil.FailErr(t, "select landed_changes", f.sqlDB.QueryRowContext(
		ctx, `SELECT id FROM landed_changes WHERE worker_job_id = ?`, "overlay-grounding",
	).Scan(&landedID))
	if landedID != "overlay-lc-w02" {
		t.Fatalf("landed_changes.id = %q, want overlay-lc-w02", landedID)
	}

	// Verify worker_results row exists for the job.
	if n := overlayCountWorkerResults(t, f.sqlDB, "overlay-grounding"); n != 1 {
		t.Fatalf("worker_results count = %d, want 1", n)
	}

	// Verify source_versions content_sha256 matches independent disk SHA-256 for every promoted file.
	for _, rel := range []string{"allowed.go", "created.go"} {
		diskBytes, readErr := os.ReadFile(filepath.Join(f.primary, rel))
		testutil.FailErr(t, "read promoted "+rel, readErr)
		sum := sha256.Sum256(diskBytes)
		wantSHA := hex.EncodeToString(sum[:])

		var gotSHA string
		testutil.FailErr(t, "select source_versions "+rel, f.sqlDB.QueryRowContext(
			ctx, `SELECT content_sha256 FROM source_versions WHERE path = ? ORDER BY seq DESC LIMIT 1`, rel,
		).Scan(&gotSHA))
		if gotSHA != wantSHA {
			t.Fatalf("source_versions(%s).content_sha256 = %q, want disk sha256 %q", rel, gotSHA, wantSHA)
		}
	}
}

// =============================================================================

// Dispositions (landed, rejected, shelved) and typed refusals
// =============================================================================

type overlayDispositionHarness struct {
	checkpoints *checkpoint.Store
	*overlaySQLFixture
	rootID    string
	records   *workerrecords.Store
	decisions sessiondecisions.Store
	ops       *workerops.Service
	reg       *tools.DefaultRegistry
	coord     workerrecords.Actor
}

func overlayNewDispositionHarness(t *testing.T, initialFiles map[string][]byte) *overlayDispositionHarness {
	t.Helper()
	f := overlayNewSQLFixture(t, initialFiles)
	var rootID string
	testutil.FailErr(t, "lookup disposition root id", f.sqlDB.QueryRowContext(
		t.Context(), `SELECT id FROM project_roots WHERE project_id = ? AND path = ? LIMIT 1`,
		testdbseed.DefaultProjectID, f.primary,
	).Scan(&rootID))
	records := workerrecords.New(f.sqlDB)
	decisions := sessiondecisions.NewSQL(f.sqlDB)
	ops := &workerops.Service{
		Coordination:     admissiontest.Allow(),
		Reader:           workerops.Reader{Records: records, Jobs: f.svcs.Queue.reads, Decisions: decisions},
		Agents:           prompts.AgentMutationCapable,
		ResumeReadyWaits: func(context.Context) (int, error) { return 0, nil },
	}
	f.merge.Names = records
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterWorkerTools", RegisterWorkerTools(reg, WorkerToolDeps{
		Ops: ops, Queue: f.svcs.Queue, Tasks: f.svcs.Queue.reads, Plan: plantest.New(t, plantest.Deps(records)), ComposePrompt: testComposePrompt,
	}))
	mgr := workspace.NewManager(filepath.Join(f.dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	f.svcs.Queue.Branches.SetWorkerWorkspaceManager(mgr)
	coord, err := mgr.CheckpointCoordinator()
	testutil.FailErr(t, "open checkpoint coordinator", err)
	return &overlayDispositionHarness{
		overlaySQLFixture: f,
		checkpoints:       coord.CheckpointStore(),
		rootID:            rootID,
		records:           records,
		decisions:         decisions,
		ops:               ops,
		reg:               reg,
		coord:             workerrecords.Actor{SessionID: f.parent, Role: workerrecords.RoleCoordinator, PrincipalID: f.parent},
	}
}

func (h *overlayDispositionHarness) createWorkerAndRound(
	t *testing.T,
	workerName, agentType, scopeMode, jobID string,
	scopePaths []string,
	branchEdits map[string][]byte,
) (workerID, childID, resultHandle string) {
	t.Helper()
	ctx := t.Context()
	scope := &api.TaskScope{Mode: api.TaskScopeMode(scopeMode), Paths: scopePaths}
	_, err := h.svcs.Queue.Enqueue(ctx, api.WorkerTask{
		ID: jobID, ParentSessionID: h.parent, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: h.primary, AgentType: agentType, Prompt: "prompt " + jobID, Brief: "brief " + jobID,
		Scope: scope,
	})
	testutil.FailErr(t, "Enqueue "+jobID, err)

	repos := sessionstore.NewSQL(h.sqlDB)
	parent, err := repos.Sessions.Get(ctx, h.parent)
	testutil.FailErr(t, "get parent", err)
	child, err := repos.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{
		AgentType: agentType, Prompt: "work " + jobID, WorkerJobID: jobID,
	})
	testutil.FailErr(t, "CreateChild "+workerName, err)
	testutil.FailErr(t, "SetChildSessionID "+jobID, h.svcs.Queue.store.SetChildSessionID(ctx, jobID, child.ID))

	w, err := h.records.CreateWorker(ctx, h.coord, workerrecords.Op{ID: "create-" + workerName}, workerrecords.WorkerSpec{
		Name: workerName, AgentType: agentType, ScopeMode: scopeMode, ChildSessionID: child.ID,
	})
	testutil.FailErr(t, "CreateWorker "+workerName, err)

	_, err = h.records.AdmitRound(ctx, h.coord, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "AdmitRound "+jobID, err)

	claimed, err := h.svcs.Queue.ClaimNext(ctx, ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "overlay-poller", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext "+jobID, err)

	if scopeMode == string(api.TaskScopeModeWrite) {
		branch := filepath.Join(h.dataDir, "worker-branches", jobID)
		overlayCopyDirFiles(t, h.primary, branch)
		baseline := testbaseline.Durable(t, "root", h.sqlDB, jobID, h.primary)
		testbaseline.RecordBranch(t, "root", h.primary, branch)
		bound, err := h.svcs.Queue.store.SetWorkerWorkspace(ctx, jobID, branch, baseline)
		testutil.FailErr(t, "SetWorkerWorkspace "+jobID, err)
		if !bound {
			t.Fatalf("SetWorkerWorkspace(%s) returned false", jobID)
		}
		overlayWriteFiles(t, branch, branchEdits)
		claimed = readBoundWorker(t, h.svcs.Queue.reads, jobID)
	}

	if scopeMode == string(api.TaskScopeModeWrite) && len(branchEdits) > 0 {
		testutil.FailErr(t, "publish result", h.checkpoints.PublishComposedManifest(ctx, checkpoint.Manifest{
			CheckpointID: "chk-" + jobID, FormatVersion: checkpoint.FormatVersion, WorkerID: jobID, TaskID: jobID, ProjectID: testdbseed.DefaultProjectID,
		}, nil))
		report := BuildChangeReport(ctx, *claimed, ChangeReportDeps{})
		comp, err := h.svcs.Queue.store.CompleteJob(
			ctx, deliveryPending, jobID, api.WorkerResult{Status: "complete", Summary: "done " + jobID, ChangeReport: &report},
			claimed.ClaimToken, api.WorkerMergeStatusPending, "", "chk-"+jobID, "",
		)
		testutil.FailErr(t, "CompleteJob "+jobID, err)
		if !comp.Committed {
			t.Fatalf("CompleteJob(%s) did not commit", jobID)
		}
	} else {
		won, err := h.svcs.Queue.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "done " + jobID})
		testutil.FailErr(t, "Complete "+jobID, err)
		if !won {
			t.Fatalf("Complete(%s) did not commit", jobID)
		}
	}
	return w.WorkerID, child.ID, overlaySingleResultID(t, h.sqlDB, jobID)
}

// decide reads the changes of a result or decides on it by a row.
func (h *overlayDispositionHarness) decide(t *testing.T, relation recordrelations.Name, callID string, values map[string]any) (string, error) {
	t.Helper()
	return decideByRow(t, h.sqlDB, h.merge, h.ops, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: h.parent, ProjectID: testdbseed.DefaultProjectID, ToolCallID: callID},
		Source:   tools.InvocationSource{ActiveRootID: h.rootID, Roots: []projectroot.RootRef{{ID: h.rootID, Path: h.primary, IsPrimary: true}}},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}, relation, values)
}

func (h *overlayDispositionHarness) runTool(t *testing.T, toolName, callID string, args map[string]any) (string, error) {
	t.Helper()
	var roster tools.TurnWorkerRoster
	if toolName == InstructWorkerTool && h.ops != nil {
		actor := workerrecords.Actor{SessionID: h.parent, Role: workerrecords.RoleCoordinator, PrincipalID: h.parent}
		aff, err := h.ops.Reader.SessionAffordances(t.Context(), actor, time.Time{})
		testutil.FailErr(t, "observe worker roster", err)
		roster = tools.TurnWorkerRoster{Known: true, Rounds: aff.ObservedRounds}
	}
	return h.reg.Run(t.Context(), toolName, args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: h.parent, ProjectID: testdbseed.DefaultProjectID, ToolCallID: callID},
		Source:   tools.InvocationSource{ActiveRootID: h.rootID, Roots: []projectroot.RootRef{{ID: h.rootID, Path: h.primary, IsPrimary: true}}},
		Turn:     tools.InvocationTurn{TurnWorkerRoster: roster},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	})
}

// Drive results to landed, rejected, and shelved through the coordinator's rows
// and a later round, and reach every typed refusal:
// OVERLAY_PROMOTE_NOT_PENDING, OVERLAY_PROMOTE_NO_PATHS, OVERLAY_REJECT_WORKER_WORKING,
// SHELVE_OVERLAY_NO_CHANGES, RESULT_CHANGES_NOT_ADMITTED, and RESULT_HANDLE_UNKNOWN.
func TestDispositionsLandedRejectedShelvedAndRefusals(t *testing.T) {
	ctx := t.Context()
	h := overlayNewDispositionHarness(t, map[string][]byte{
		"a.go": []byte("package p\nconst A = 1\n"),
		"b.go": []byte("package p\nconst B = 1\n"),
		"c.go": []byte("package p\nconst C = 1\n"),
	})

	// 1. Landed disposition by a row (addressed by result handle).
	_, _, handleLand := h.createWorkerAndRound(t, "w-land", "implementer", "write", "overlay-land",
		[]string{"a.go"}, map[string][]byte{"a.go": []byte("package p\nconst A = 2\n")})
	_, err := h.decide(t, recordrelations.Landings, "call-land", map[string]any{"overlay_id": handleLand})
	testutil.FailErr(t, "land", err)
	rawA, err := os.ReadFile(filepath.Join(h.primary, "a.go"))
	testutil.FailErr(t, "read landed a.go", err)
	if string(rawA) != "package p\nconst A = 2\n" {
		t.Fatalf("landed a.go = %q", rawA)
	}
	var landState string
	testutil.FailErr(t, "query landed change_state", h.sqlDB.QueryRowContext(
		ctx, `SELECT change_state FROM worker_result_dispositions WHERE result_id = ?`, handleLand,
	).Scan(&landState))
	if landState != "landed" {
		t.Fatalf("landed change_state = %q, want landed", landState)
	}
	// Re-promoting an already-landed result hits RESULT_CHANGES_NOT_ADMITTED (via tool)
	// and OVERLAY_PROMOTE_NOT_PENDING (via MergeService directly).
	_, err = h.decide(t, recordrelations.Landings, "call-land-dup", map[string]any{"overlay_id": handleLand})
	overlayRequireRejectCode(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, err = h.merge.PromoteOverlay(ctx, h.parent, "overlay-land", api.PromoteOverlayInput{})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteNotPending.String())

	// 2. Rejected disposition by a row — primary untouched, child session survives.
	_, childReject, handleReject := h.createWorkerAndRound(t, "w-reject", "implementer", "write", "overlay-reject",
		[]string{"b.go"}, map[string][]byte{"b.go": []byte("package p\nconst B = 99\n")})
	_, err = h.decide(t, recordrelations.Rejections, "call-reject", map[string]any{"overlay_id": handleReject, "reason": "not needed"})
	testutil.FailErr(t, "reject", err)
	rawB, err := os.ReadFile(filepath.Join(h.primary, "b.go"))
	testutil.FailErr(t, "read rejected b.go", err)
	if string(rawB) != "package p\nconst B = 1\n" {
		t.Fatalf("rejected b.go mutated primary: %q", rawB)
	}
	if _, err := sessionstore.NewSQL(h.sqlDB).Sessions.Get(ctx, childReject); err != nil {
		t.Fatalf("child session did not survive rejection: %v", err)
	}
	var rejectState string
	testutil.FailErr(t, "query rejected change_state", h.sqlDB.QueryRowContext(
		ctx, `SELECT change_state FROM worker_result_dispositions WHERE result_id = ?`, handleReject,
	).Scan(&rejectState))
	if rejectState != "rejected" {
		t.Fatalf("rejected change_state = %q, want rejected", rejectState)
	}

	// 3. Shelved disposition by a row; a later round via instruct_worker ends shelved state.
	_, _, handleShelve := h.createWorkerAndRound(t, "w-shelve", "implementer", "write", "overlay-shelve",
		[]string{"c.go"}, map[string][]byte{"c.go": []byte("package p\nconst C = 3\n")})
	shelveOut, err := h.decide(t, recordrelations.Shelvings, "call-shelve", map[string]any{"overlay_id": handleShelve, "reason": "defer for now"})
	testutil.FailErr(t, "shelve", err)
	var shelveReceipt map[string]any
	testutil.FailErr(t, "decode shelve receipt", json.Unmarshal([]byte(shelveOut), &shelveReceipt))
	if shelveReceipt["accounted"] != true {
		t.Fatalf("shelve receipt = %s", shelveOut)
	}
	rawC, err := os.ReadFile(filepath.Join(h.primary, "c.go"))
	testutil.FailErr(t, "read shelved c.go", err)
	if string(rawC) != "package p\nconst C = 1\n" {
		t.Fatalf("shelved c.go mutated primary: %q", rawC)
	}
	// 4. OVERLAY_PROMOTE_NO_PATHS (pending overlay with unmatched path filter) &
	//    OVERLAY_PROMOTE_NOT_PENDING / RESULT_CHANGES_NOT_ADMITTED on zero-change write worker.
	_, err = h.merge.PreviewForSession(ctx, h.parent, "overlay-shelve", "summary", []string{"unmatched.go"})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteNoPaths.String())

	_, _, handleNoChanges := h.createWorkerAndRound(t, "w-noop", "implementer", "write", "overlay-noop",
		[]string{"a.go"}, nil)
	_, err = h.decide(t, recordrelations.Shelvings, "call-shelve-noop", map[string]any{"overlay_id": handleNoChanges, "reason": "empty"})
	overlayRequireRejectCode(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, err = h.merge.PreviewForSession(ctx, h.parent, "overlay-noop", "summary", nil)
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteNotPending.String())

	// 5. RESULT_CHANGES_NOT_ADMITTED: read-only worker result cannot be promoted or shelved.
	_, _, handleReadOnly := h.createWorkerAndRound(t, "w-read", "repo-researcher", "read", "overlay-read", nil, nil)
	_, err = h.decide(t, recordrelations.Landings, "call-promote-ro", map[string]any{"overlay_id": handleReadOnly})
	overlayRequireRejectCode(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, err = h.decide(t, recordrelations.Shelvings, "call-shelve-ro", map[string]any{"overlay_id": handleReadOnly, "reason": "nope"})
	overlayRequireRejectCode(t, err, "RESULT_CHANGES_NOT_ADMITTED")

	// 6. Starting a later round on the shelved worker ends the shelved state and transitions it to working;
	// while that later round is active, RejectOverlay on the earlier round hits OVERLAY_REJECT_WORKER_WORKING.
	instructOut, err := h.runTool(t, InstructWorkerTool, "call-shelve-next", map[string]any{
		"worker": "w-shelve", "instructions": "continue with revised approach", "agent_type": "implementer",
	})
	testutil.FailErr(t, "instruct_worker after shelve", err)
	if !strings.Contains(instructOut, `"outcome":"started"`) {
		t.Fatalf("instruct after shelve = %s", instructOut)
	}
	_, err = h.merge.RejectOverlay(ctx, h.parent, "overlay-shelve", "cannot reject while working")
	overlayRequireRejectCode(t, err, policycode.OverlayRejectWorkerWorking.String())

	// 7. RESULT_HANDLE_UNKNOWN: stale/unknown handle rejected for every decision.
	for _, relation := range []recordrelations.Name{recordrelations.Landings, recordrelations.Rejections, recordrelations.Shelvings} {
		_, err = h.decide(t, relation, "call-unknown-"+string(relation), map[string]any{
			"overlay_id": "result-does-not-exist", "reason": "stale",
		})
		overlayRequireRejectCode(t, err, "RESULT_HANDLE_UNKNOWN")
	}
}

// =============================================================================

// Verification receipts & multi-worker overlay merge plan
// =============================================================================

// A mutable preview requires matching settled checks and fresh trunk observations.
func TestVerificationReceiptsInvalidateOnSourceChange(t *testing.T) {
	ctx := t.Context()
	f := overlayNewSQLFixture(t, map[string][]byte{
		"calc.go": []byte("package calc\nfunc Add(a, b int) int { return a + b }\n"),
	})
	branch, _ := f.seedPendingWorker(
		t, "overlay-verify",
		[]string{"calc.go"},
		map[string][]byte{"calc.go": []byte("package calc\nfunc Add(a, b int) int { return a + b + 0 }\n")},
		nil,
	)
	task, ok := f.svcs.Queue.reads.Get("overlay-verify")
	if !ok {
		t.Fatal("missing overlay-verify")
	}
	repos := sessionstore.NewSQL(f.sqlDB)
	parentSess, err := repos.Sessions.Get(ctx, f.parent)
	testutil.FailErr(t, "get parent session", err)
	childSess, err := repos.Sessions.CreateChild(ctx, parentSess, api.SpawnChildRequest{
		AgentType: "implementer", Prompt: "verify", WorkerJobID: task.ID,
	})
	testutil.FailErr(t, "CreateChild verify", err)
	testutil.FailErr(t, "bind child session", f.svcs.Queue.store.SetChildSessionID(ctx, task.ID, childSess.ID))

	// Compute the exact revision & root digest of the worker branch at verification time.
	origRev, origDigest := invocation.SourceRevisionForRoot(branch)
	if origDigest == "" {
		t.Fatal("expected non-empty source root digest for worker branch")
	}

	task.ChildSessionID = childSess.ID
	task.Result = &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{
		SourceRevision: origRev, SourceRootDigest: origDigest, SettledCheckIds: []string{"overlay-receipt-1"},
	}}
	f.merge.Queue = &answerStubQueue{task: task}
	workspaces := workerworkspace.New(nil, nil, nil)
	t.Cleanup(workspaces.Close)
	workspaces.EnsureTracker(task.ID, childSess.ID, f.primary, branch, []projectroot.RootRef{{ID: task.WorkspaceRootID, Path: f.primary, IsPrimary: true}})
	if _, ok := workspaces.BindVerificationReceipt(task.ID, childSess.ID, task.WorkspacePath, branch, "check", origRev, []string{task.WorkspaceRootID}); !ok {
		t.Fatal("missing source binding")
	}
	receipt := &api.InvocationReceipt{
		ID: "overlay-receipt-1", ToolCallID: "check", Tool: "verify", Status: api.InvocationStatusCompleted,
		SourceRevision: origRev, SourceRootDigest: origDigest, SourceVerdict: api.SourceVerdictPassed,
	}
	f.merge.Evidence = SourceEvidenceContext{
		Workspaces: workspaces,
		SourceRuns: func(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error) { return nil, nil },
		JobMessages: func(context.Context, string, string) ([]api.Message, error) {
			return []api.Message{{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Invocation: receipt}}}, nil
		},
	}

	// While source matches the receipt's revision & digest, evidence is satisfied.
	out, err := f.merge.PreviewForSession(ctx, f.parent, task.ID, "summary", nil)
	testutil.FailErr(t, "PreviewForSession current receipt", err)
	if out.SourceEvidence == nil || out.SourceEvidence.Status != workercompletion.EvidenceStatusSatisfied {
		t.Fatalf("current receipt evidence = %+v, want satisfied", out.SourceEvidence)
	}
	if out.SourceEvidence.SourceRootDigest != origDigest || out.SourceEvidence.SourceRevision != origRev {
		t.Fatalf("receipt identity = (%q, %q), want (%q, %q)",
			out.SourceEvidence.SourceRevision, out.SourceEvidence.SourceRootDigest, origRev, origDigest)
	}

	for _, mismatch := range []string{"digest", "revision", "receipt", "dirty"} {
		before := *task.Result.ChangeReport
		switch mismatch {
		case "digest":
			task.Result.ChangeReport.SourceRootDigest += "-changed"
		case "revision":
			task.Result.ChangeReport.SourceRevision += "-changed"
		case "receipt":
			task.Result.ChangeReport.SettledCheckIds = []string{"other"}
		case "dirty":
			task.Result.ChangeReport.WorkspaceDirty = true
		}
		preview, err := f.merge.PreviewForSession(ctx, f.parent, task.ID, "summary", nil)
		testutil.FailErr(t, "preview mismatched check", err)
		if preview.SourceEvidence == nil || preview.SourceEvidence.Status != workercompletion.EvidenceStatusUnmet {
			t.Fatalf("%s evidence = %+v, want unmet", mismatch, preview.SourceEvidence)
		}
		task.Result.ChangeReport = &before
	}
	// Advance a dependency in the trunk without changing the worker's copy.
	overlayWriteFiles(t, f.primary, map[string][]byte{"dependency.go": []byte("package calc\n")})
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: f.primary, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
		Changes: []repochange.WorktreeChange{{Path: "dependency.go", Kind: repochange.WorktreeChangeStructural}},
	})
	stale, err := f.merge.PreviewForSession(ctx, f.parent, task.ID, "summary", nil)
	testutil.FailErr(t, "preview after trunk change", err)
	if stale.SourceEvidence == nil || stale.SourceEvidence.Status != workercompletion.EvidenceStatusUnmet {
		t.Fatalf("validation after trunk change = %+v, want unmet", stale.SourceEvidence)
	}
}

type overlayJobNamesMap map[string]workerrecords.JobNames

func (m overlayJobNamesMap) NamesByJob(_ context.Context, jobID string) (workerrecords.JobNames, bool, error) {
	names, ok := m[jobID]
	return names, ok, nil
}

// The merge plan and landing of disjoint and overlapping results, with conflicts
// resolved and nothing overwritten silently.
func TestMultiWorkerOverlayMergePlanAndPromotion(t *testing.T) {
	ctx := t.Context()

	t.Run("disjoint_overlays", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"one.go": []byte("package p\nconst One = 1\n"),
			"two.go": []byte("package p\nconst Two = 1\n"),
		})
		f.seedPendingWorker(t, "overlay-plan-1", []string{"one.go"}, map[string][]byte{
			"one.go": []byte("package p\nconst One = 10\n"),
		}, nil)
		f.seedPendingWorker(t, "overlay-plan-2", []string{"two.go"}, map[string][]byte{
			"two.go": []byte("package p\nconst Two = 20\n"),
		}, nil)
		f.merge.Sessions = overlayPendingSessionLister{merge: f.merge, queue: f.svcs.Queue, ids: []string{"overlay-plan-1", "overlay-plan-2"}}

		t1, _ := f.svcs.Tasks.Get("overlay-plan-1")
		t2, _ := f.svcs.Tasks.Get("overlay-plan-2")
		p1, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-plan-1", "summary", nil)
		testutil.FailErr(t, "preview plan-1", err)
		p2, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-plan-2", "summary", nil)
		testutil.FailErr(t, "preview plan-2", err)

		if len(p1.OverlapOverlayIDs)+len(p2.OverlapOverlayIDs) > 0 || p1.UnknownOverlap != nil || p2.UnknownOverlap != nil {
			t.Fatal("disjoint changes reported as overlapping")
		}
		handleToJob := map[string]string{"r-plan-1": "overlay-plan-1", "r-plan-2": "overlay-plan-2"}
		latest := []overlayplan.LatestResult{
			{Worker: "w-1", Handle: "r-plan-1", Jobs: []api.WorkerTask{*t1}},
			{Worker: "w-2", Handle: "r-plan-2", Jobs: []api.WorkerTask{*t2}},
		}
		plan := overlayplan.Build(latest)
		if plan.PendingCount != 2 || len(plan.Entries) != 2 || len(plan.SharedPaths) != 0 {
			t.Fatalf("unexpected disjoint plan %+v", plan)
		}
		for _, entry := range plan.Entries {
			handle := entry.OverlayID
			out, err := f.merge.PromoteOverlay(ctx, f.parent, handleToJob[handle], api.PromoteOverlayInput{})
			testutil.FailErr(t, "promote "+handle, err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promote %s status = %q, want merged", handle, out.Status)
			}
		}
		expected := t.TempDir()
		overlayWriteFiles(t, expected, map[string][]byte{
			"one.go": []byte("package p\nconst One = 10\n"),
			"two.go": []byte("package p\nconst Two = 20\n"),
		})
		if got, want := overlayHashTree(t, f.primary), overlayHashTree(t, expected); got != want {
			t.Fatalf("primary tree after disjoint sequence = %s, want %s", got, want)
		}
	})

	t.Run("overlapping_overlays_and_explicit_resolution", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"shared.go": []byte("package p\nconst Shared = \"base\"\n"),
		})
		f.seedPendingWorker(t, "overlay-ov-1", []string{"shared.go", "a_extra.go"}, map[string][]byte{
			"shared.go":  []byte("package p\nconst Shared = \"from-1\"\n"),
			"a_extra.go": []byte("package p\nconst AExtra = 1\n"),
		}, nil)
		f.seedPendingWorker(t, "overlay-ov-2", []string{"shared.go", "b_extra.go"}, map[string][]byte{
			"shared.go":  []byte("package p\nconst Shared = \"from-2\"\n"),
			"b_extra.go": []byte("package p\nconst BExtra = 2\n"),
		}, nil)
		f.merge.Sessions = overlayPendingSessionLister{merge: f.merge, queue: f.svcs.Queue, ids: []string{"overlay-ov-1", "overlay-ov-2"}}
		f.merge.Names = overlayJobNamesMap{
			"overlay-ov-1": {Worker: "w-ov-1", Handle: "r-ov-1"},
			"overlay-ov-2": {Worker: "w-ov-2", Handle: "r-ov-2"},
		}

		t1, _ := f.svcs.Tasks.Get("overlay-ov-1")
		t2, _ := f.svcs.Tasks.Get("overlay-ov-2")
		p1, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-ov-1", "summary", nil)
		testutil.FailErr(t, "preview ov-1", err)
		p2, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-ov-2", "summary", nil)
		testutil.FailErr(t, "preview ov-2", err)
		if !slices.Equal(p1.OverlapOverlayIDs, []string{"r-ov-2"}) || !slices.Equal(p2.OverlapOverlayIDs, []string{"r-ov-1"}) {
			t.Fatalf("shared file results %v %v", p1.OverlapOverlayIDs, p2.OverlapOverlayIDs)
		}
		latest := []overlayplan.LatestResult{
			{Worker: "w-ov-1", Handle: "r-ov-1", Jobs: []api.WorkerTask{*t1}},
			{Worker: "w-ov-2", Handle: "r-ov-2", Jobs: []api.WorkerTask{*t2}},
		}
		plan := overlayplan.Build(latest)
		if len(plan.Entries) != 2 {
			t.Fatalf("pending: %+v", plan)
		}
		firstJob, secondJob := "overlay-ov-1", "overlay-ov-2"
		out1, err := f.merge.PromoteOverlay(ctx, f.parent, firstJob, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote first in sequence", err)
		if out1.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("first status = %q, want merged", out1.Status)
		}
		afterFirstHash := overlayHashTree(t, f.primary)

		// Step 2: Second overlay conflicts — never silently overwrites first overlay's bytes.
		_, err = f.merge.PromoteOverlay(ctx, f.parent, secondJob, api.PromoteOverlayInput{})
		if !errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) {
			t.Fatalf("second save with stale preview: %v", err)
		}
		if got := overlayHashTree(t, f.primary); got != afterFirstHash {
			t.Fatalf("stale preview altered primary tree: %s != %s", got, afterFirstHash)
		}
		fresh, err := f.merge.PreviewForSession(ctx, f.parent, secondJob, "summary", nil)
		testutil.FailErr(t, "refresh second preview", err)
		if len(fresh.Conflicts) != 1 || fresh.Conflicts[0].Path != "shared.go" {
			t.Fatalf("refreshed conflicts = %+v", fresh.Conflicts)
		}
		_, err = f.merge.PromoteOverlay(ctx, f.parent, secondJob, api.PromoteOverlayInput{})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if got := overlayHashTree(t, f.primary); got != afterFirstHash {
			t.Fatalf("conflicting second overlay altered primary tree: %s != %s", got, afterFirstHash)
		}

		// Step 3: Explicit conflict resolution lands second overlay cleanly with combined intent.
		out2, err := f.merge.PromoteOverlay(ctx, f.parent, secondJob, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:    "shared.go",
				Content: "package p\nconst Shared = \"merged-1-and-2\"\n",
			}},
		})
		testutil.FailErr(t, "promote second with resolution", err)
		if out2.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("second status = %q, want merged", out2.Status)
		}
		expected := t.TempDir()
		overlayWriteFiles(t, expected, map[string][]byte{
			"shared.go":  []byte("package p\nconst Shared = \"merged-1-and-2\"\n"),
			"a_extra.go": []byte("package p\nconst AExtra = 1\n"),
			"b_extra.go": []byte("package p\nconst BExtra = 2\n"),
		})
		if got, want := overlayHashTree(t, f.primary), overlayHashTree(t, expected); got != want {
			t.Fatalf("primary tree after resolved sequence = %s, want %s", got, want)
		}
	})
}

func TestPreviewOverlapCoversOnlySelectedPaths(t *testing.T) {
	ctx := t.Context()
	files := func(x, y string) map[string][]byte {
		return map[string][]byte{"x.txt": []byte(x + "\n"), "y.txt": []byte(y + "\n")}
	}
	f := overlayNewSQLFixture(t, files("now", "base"))
	paths := []string{"x.txt", "y.txt"}
	f.seedPendingWorker(t, "a", paths, files("mine", "mine"), nil)
	overlayWriteFiles(t, f.primary, files("now", "now"))
	f.seedPendingWorker(t, "b", paths, files("rival", "base"), nil)
	roster := overlayPendingSessionLister{merge: f.merge, queue: f.svcs.Queue, ids: []string{"a", "b"}}
	f.merge.Sessions = roster
	f.merge.Names = overlayJobNamesMap{"b": {Handle: "result-b"}}
	for _, selection := range [][]string{paths[:1], paths[1:], nil} {
		preview, err := f.merge.PreviewForSession(ctx, f.parent, "a", "summary", selection)
		testutil.FailErr(t, "preview selected paths", err)
		if selection == nil {
			selection = paths
		}
		if len(preview.PathStatus) != len(selection) {
			t.Fatalf("preview %v %+v", selection, preview.PathStatus)
		}
		for i, row := range preview.PathStatus {
			if row.Path != selection[i] || !slices.Equal(row.OverlapOverlayIDs, []string{"result-b"}) {
				t.Fatalf("wrong file or handles %+v", row)
			}
		}
		for _, c := range preview.Conflicts {
			if !slices.Equal(c.OverlapOverlayIDs, []string{"result-b"}) {
				t.Fatalf("conflict missing sibling %+v", c)
			}
		}
	}
	f.merge.Names = overlayJobNamesMap{}
	preview, err := f.merge.PreviewForSession(ctx, f.parent, "a", "summary", nil)
	testutil.FailErr(t, "preview without result name", err)
	summary, err := ProjectOverlayToolResult(preview)
	testutil.FailErr(t, "preview with missing handle", err)
	if summary.OverlapGuidance == "" {
		t.Fatal("missing guidance on unknown overlap")
	}
	if preview.UnknownOverlap == nil || preview.UnknownOverlap.UnnamedCount != 1 || len(preview.OverlapOverlayIDs) > 0 {
		t.Fatalf("missing result name across two paths: %+v, %v", preview.UnknownOverlap, preview.OverlapOverlayIDs)
	}
}

func TestPreviewOverlapsNameOnlyPendingResultsOnTheSamePath(t *testing.T) {
	f := overlayNewSQLFixture(t, map[string][]byte{"base.txt": []byte("base")})
	paths := []string{"books/chapter", "notes", "separate"}
	f.seedPendingWorker(t, "chosen", paths, map[string][]byte{"books/chapter": []byte("chapter"), "notes": []byte("mine"), "separate": []byte("local")}, nil)
	f.seedPendingWorker(t, "editor", []string{"books", "notes"}, map[string][]byte{"books": []byte("book"), "notes": []byte("edited")}, nil)
	f.seedPendingWorker(t, "author", []string{"books/chapter", "notes/page"}, map[string][]byte{"books/chapter": []byte("first"), "notes/page": []byte("page")}, nil)
	f.merge.Names = overlayJobNamesMap{"author": {Handle: "r-author"}, "editor": {Handle: "r-editor"}}
	for _, jobs := range [][]string{nil, {"author"}, {"editor"}, {"author", "editor"}} {
		f.merge.Sessions = overlayPendingSessionLister{merge: f.merge, queue: f.svcs.Queue, ids: append([]string{"chosen"}, jobs...)}
		var want []string
		for _, id := range jobs {
			want = append(want, "r-"+id)
		}
		result, err := f.merge.PreviewForSession(t.Context(), f.parent, "chosen", "summary", nil)
		testutil.FailErr(t, "preview shared paths", err)
		if result.UnknownOverlap != nil || !slices.Equal(result.OverlapOverlayIDs, want) {
			t.Fatalf("jobs %v: handles %v, unknown %+v", jobs, result.OverlapOverlayIDs, result.UnknownOverlap)
		}
		summary, err := ProjectOverlayToolResult(result)
		testutil.FailErr(t, "summarize shared paths", err)
		if (summary.OverlapGuidance != "") != (len(jobs) > 0) {
			t.Fatalf("guidance presence for jobs %v", jobs)
		}
		if len(jobs) == 0 {
			if len(summary.SharedCleanPaths) > 0 {
				t.Fatal("no other pending results")
			}
			continue
		}
		if len(summary.SharedCleanPaths) != 2 {
			t.Fatalf("jobs %v: shared clean paths %+v, all statuses %+v", jobs, summary.SharedCleanPaths, result.PathStatus)
		}
		for i, row := range summary.SharedCleanPaths {
			if row.Path != paths[i] || !slices.Equal(row.OverlapOverlayIDs, want) {
				t.Fatalf("jobs %v: shared row %+v", jobs, row)
			}
		}
	}
}

func TestPreviewOverlapAfterProjectEdit(t *testing.T) {
	ctx := t.Context()
	f := overlayNewSQLFixture(t, map[string][]byte{"conflict": []byte("base\n"), "clean": []byte("base\n")})
	names := overlayJobNamesMap{"chosen": {Handle: "r-chosen"}, "a": {Handle: "r-a"}, "b": {Handle: "r-b"}}
	var latest []overlayplan.LatestResult
	for _, id := range []string{"chosen", "a", "b"} {
		edits := map[string][]byte{}
		if id != "b" {
			edits["conflict"] = []byte(id + "\n")
		}
		if id != "a" {
			edits["clean"] = []byte(id + "\n")
		}
		f.seedPendingWorker(t, id, []string{"."}, edits, nil)
		task, ok := f.svcs.Tasks.Get(id)
		if !ok || task.Result == nil {
			t.Fatalf("missing result for %s", id)
		}
		report := BuildChangeReport(ctx, *task, ChangeReportDeps{})
		task.Result.ChangeReport = &report
		latest = append(latest, overlayplan.LatestResult{Worker: id, Handle: names[id].Handle, Jobs: []api.WorkerTask{*task}})
	}
	f.merge.Names = names
	f.merge.Sessions = overlayPendingSessionLister{merge: f.merge, queue: f.svcs.Queue, ids: []string{"chosen", "a", "b"}}
	before := overlayplan.Build(latest)
	if len(before.SharedPaths) != 2 {
		t.Fatalf("recorded shares %+v", before)
	}
	first, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", nil)
	testutil.FailErr(t, "initial preview", err)
	if len(first.Conflicts) != 0 {
		t.Fatalf("initial conflicts %+v", first.Conflicts)
	}
	overlayWriteFiles(t, f.primary, map[string][]byte{"conflict": []byte("newer\n")})
	second, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", nil)
	testutil.FailErr(t, "fresh preview", err)
	if len(second.Conflicts) != 1 || !slices.Equal(second.Conflicts[0].OverlapOverlayIDs, []string{"r-a"}) {
		t.Fatalf("fresh conflicts %+v", second.Conflicts)
	}
	if after := overlayplan.Build(latest); !reflect.DeepEqual(before, after) {
		t.Fatalf("recorded rows changed after preview %+v", after)
	}
	for _, known := range []bool{true, false} {
		if !known {
			delete(names, "a")
		}
		refused, err := f.merge.PromoteOverlay(ctx, f.parent, "chosen", api.PromoteOverlayInput{})
		rejection := overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		ids, _ := rejection.Data["overlap_overlay_ids"].([]string)
		if known && !slices.Equal(ids, []string{"r-a"}) || !known && len(ids) != 0 {
			t.Errorf("conflict names include unrelated clean paths: %v", ids)
		}
		projected, err := ProjectOverlayToolResult(refused)
		testutil.FailErr(t, "project refusal", err)
		if projected.OverlapGuidance == "" || !known && (projected.UnknownOverlap == nil || projected.UnknownOverlap.UnnamedCount != 1) {
			t.Errorf("missing conflict guidance or names %+v", projected)
		}
	}
}

func TestSupersededPhaseWorkerKeepsChangesDecidable(t *testing.T) {
	ctx := t.Context()
	const origMain = "package p\nconst Val = 1\n"
	const editedMain = "package p\nconst Val = 2\n"

	for _, tc := range []struct {
		name             string
		runningAtReentry bool
		shelveBefore     bool
		shelveAfter      bool
	}{
		{name: "settled", runningAtReentry: false},
		{name: "settled_shelved_before", runningAtReentry: false, shelveBefore: true},
		{name: "settled_shelved_after", runningAtReentry: false, shelveAfter: true},
		{name: "running", runningAtReentry: true},
		{name: "running_shelved_after", runningAtReentry: true, shelveAfter: true},
	} {
		for _, action := range []string{"promote", "reject"} {
			t.Run(tc.name+"_"+action, func(t *testing.T) {
				runningAtReentry := tc.runningAtReentry
				mode := tc.name
				h := overlayNewDispositionHarness(t, map[string][]byte{
					"main.go": []byte(origMain),
				})
				h.svcs.Queue.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
				testdbseed.InsertWorkflowRun(t, h.sqlDB, "run-rework", h.parent, testdbseed.DefaultProjectID)

				jobID := "job-" + mode + "-" + action
				scope := &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}}
				_, err := h.svcs.Queue.Enqueue(ctx, api.WorkerTask{
					ID: jobID, ParentSessionID: h.parent, ProjectID: testdbseed.DefaultProjectID,
					WorkspacePath: h.primary, AgentType: "implementer", Prompt: "edit main.go", Brief: "edit main.go",
					Scope: scope, WorkflowRunID: "run-rework", WorkflowPhase: "build", WorkflowWorkID: "work-1",
				})
				testutil.FailErr(t, "Enqueue", err)

				repos := sessionstore.NewSQL(h.sqlDB)
				parent, err := repos.Sessions.Get(ctx, h.parent)
				testutil.FailErr(t, "get parent", err)
				child, err := repos.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{
					AgentType: "implementer", Prompt: "work " + jobID, WorkerJobID: jobID,
				})
				testutil.FailErr(t, "CreateChild", err)
				testutil.FailErr(t, "SetChildSessionID", h.svcs.Queue.store.SetChildSessionID(ctx, jobID, child.ID))

				w, err := h.records.CreateWorker(ctx, h.coord, workerrecords.Op{ID: "create-w"}, workerrecords.WorkerSpec{
					Name: "builder", AgentType: "implementer", ScopeMode: "write", ChildSessionID: child.ID,
					WorkflowRunID: "run-rework", WorkflowPhase: "build", WorkflowWorkID: "work-1",
				})
				testutil.FailErr(t, "CreateWorker", err)
				_, err = h.records.AdmitRound(ctx, h.coord, workerrecords.Op{ID: "admit-r1"}, w.WorkerID, workerrecords.RoundSpec{
					JobID: jobID, ExecutionTarget: "local",
				})
				testutil.FailErr(t, "AdmitRound", err)

				claimed, err := h.svcs.Queue.ClaimNext(ctx, ClaimRequest{
					ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "poller", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "ClaimNext", err)

				branch := filepath.Join(h.dataDir, "worker-branches", jobID)
				overlayCopyDirFiles(t, h.primary, branch)
				baseline := testbaseline.Durable(t, "root", h.sqlDB, jobID, h.primary)
				testbaseline.RecordBranch(t, "root", h.primary, branch)
				bound, err := h.svcs.Queue.store.SetWorkerWorkspace(ctx, jobID, branch, baseline)
				testutil.FailErr(t, "SetWorkerWorkspace", err)
				if !bound {
					t.Fatal("SetWorkerWorkspace returned false")
				}
				overlayWriteFiles(t, branch, map[string][]byte{"main.go": []byte(editedMain)})
				testutil.FailErr(t, "publish result", h.checkpoints.PublishComposedManifest(ctx, checkpoint.Manifest{
					CheckpointID: "chk-" + jobID, FormatVersion: checkpoint.FormatVersion, WorkerID: jobID, TaskID: jobID, ProjectID: testdbseed.DefaultProjectID,
				}, nil))
				claimed.WorkspaceRoot = branch
				claimed.WorkspaceBaselinePath = baseline

				settleWithChanges := func() {
					comp, err := h.svcs.Queue.store.CompleteJob(
						ctx, deliveryPending, jobID, api.WorkerResult{Status: "complete", Summary: "edited main.go"},
						claimed.ClaimToken, api.WorkerMergeStatusPending, "", "chk-"+jobID, "",
					)
					testutil.FailErr(t, "CompleteJob", err)
					if !comp.Committed {
						t.Fatal("CompleteJob did not commit")
					}
				}

				if !runningAtReentry {
					settleWithChanges()
					if tc.shelveBefore {
						handleBefore := overlaySingleResultID(t, h.sqlDB, jobID)
						_, err = h.decide(t, recordrelations.Shelvings, "call-shelve-before", map[string]any{"overlay_id": handleBefore, "reason": "set aside before rework"})
						testutil.FailErr(t, "shelve before phase re-entry", err)
					}
				}

				// Phase "build" is re-entered: supersede phase workers and request cancellation.
				now := timelayout.Format(time.Now().UTC())
				q := db.New(h.sqlDB)
				testutil.FailErr(t, "SupersedePhaseWorkers", q.SupersedePhaseWorkers(ctx, db.SupersedePhaseWorkersParams{
					ClosedAt:      db.NullString(now),
					ClosedReason:  workerrecords.CloseSuperseded,
					WorkflowRunID: db.NullString("run-rework"),
					WorkflowPhase: "build",
				}))
				testutil.FailErr(t, "RequestPhaseWorkerCancellation", q.RequestPhaseWorkerCancellation(ctx, db.RequestPhaseWorkerCancellationParams{
					RequestedAt:   db.NullString(now),
					WorkflowRunID: db.NullString("run-rework"),
					WorkflowPhase: "build",
				}))

				loaded, err := h.records.Worker(ctx, h.coord, w.WorkerID)
				testutil.FailErr(t, "load superseded worker", err)
				if loaded.ClosedReason != workerrecords.CloseSuperseded {
					t.Fatalf("closed_reason = %q, want %q", loaded.ClosedReason, workerrecords.CloseSuperseded)
				}

				if runningAtReentry {
					var cancelReq string
					testutil.FailErr(t, "check cancel_requested_at", h.sqlDB.QueryRowContext(
						ctx, `SELECT COALESCE(cancel_requested_at, '') FROM worker_jobs WHERE id = ?`, jobID,
					).Scan(&cancelReq))
					if cancelReq == "" {
						t.Fatal("expected cancel_requested_at to be set on running job at phase re-entry")
					}
					// The stopped running round settles through cancellation with its kept checkpoint.
					won, err := h.svcs.Queue.store.CancelJob(ctx, jobID, &api.WorkerResult{Status: "canceled"}, keptChanges{checkpointID: "chk-" + jobID})
					testutil.FailErr(t, "CancelJob", err)
					if !won {
						t.Fatal("CancelJob did not commit")
					}
				}

				handle := overlaySingleResultID(t, h.sqlDB, jobID)
				if tc.shelveAfter {
					_, err = h.decide(t, recordrelations.Shelvings, "call-shelve-after", map[string]any{"overlay_id": handle, "reason": "set aside after rework"})
					testutil.FailErr(t, "shelve after phase re-entry", err)
				}
				verifySupersededRosterAndDecision(t, h, jobID, handle, action, origMain, editedMain, tc.shelveBefore || tc.shelveAfter)
			})
		}
	}
}

func verifySupersededRosterAndDecision(t *testing.T, h *overlayDispositionHarness, jobID, handle, action, origMain, editedMain string, shelved bool) {
	t.Helper()
	ctx := t.Context()
	// Coordinator roster surfaces the superseded worker's decidable changes (open or shelved).
	rosterSrc := workerroster.Source{Reader: h.ops.Reader}
	roster, err := rosterSrc.Build(ctx, h.parent)
	testutil.FailErr(t, "build roster", err)
	foundOnRoster := false
	for _, row := range roster.Rows {
		if row.Name == "builder" && row.State == api.WorkerStateClosed && row.Result != nil && row.Result.Handle == handle {
			foundOnRoster = true
		}
	}
	if !foundOnRoster {
		t.Fatalf("superseded worker with undecided changes missing from roster: %+v", roster.Rows)
	}
	tasks, err := h.svcs.Tasks.ListBySession(ctx, testdbseed.DefaultProjectID, h.parent)
	testutil.FailErr(t, "read superseded worker", err)
	latest, err := rosterSrc.LatestResults(ctx, h.parent, tasks, "")
	testutil.FailErr(t, "LatestResults", err)
	if shelved {
		if len(latest) != 0 {
			t.Fatalf("shelved result appears open: %+v", latest)
		}
	} else if len(latest) != 1 || latest[0].Handle != handle || len(latest[0].Jobs) != 1 || latest[0].Jobs[0].ID != jobID {
		t.Fatalf("open results %+v, want %s as %s", latest, jobID, handle)
	}

	// Coordinator previews, then lands or rejects through the real tools.
	_, err = h.decide(t, recordrelations.ResultChanges, "call-preview", map[string]any{"overlay_id": handle})
	testutil.FailErr(t, "preview on superseded worker", err)

	switch action {
	case "promote":
		_, err = h.decide(t, recordrelations.Landings, "call-promote", map[string]any{"overlay_id": handle})
		testutil.FailErr(t, "land on superseded worker", err)
		raw, err := os.ReadFile(filepath.Join(h.primary, "main.go"))
		testutil.FailErr(t, "read landed main.go", err)
		if string(raw) != editedMain {
			t.Fatalf("primary main.go = %q, want %q", string(raw), editedMain)
		}
	case "reject":
		_, err = h.decide(t, recordrelations.Rejections, "call-reject", map[string]any{"overlay_id": handle, "reason": "superseded by rework"})
		testutil.FailErr(t, "reject on superseded worker", err)
		raw, err := os.ReadFile(filepath.Join(h.primary, "main.go"))
		testutil.FailErr(t, "read untouched main.go", err)
		if string(raw) != origMain {
			t.Fatalf("primary main.go = %q, want %q", string(raw), origMain)
		}
	}

	// Verify the decision persisted and settled the superseded worker on the roster.
	wantState := workerrecords.ChangeLanded
	if action == "reject" {
		wantState = workerrecords.ChangeRejected
	}
	disps, err := h.records.Dispositions(ctx, h.coord, h.recordsWorkerIDForJob(t, jobID))
	testutil.FailErr(t, "read dispositions after decision", err)
	matchedDisp := false
	for _, d := range disps {
		if d.ResultID == handle && d.ChangeState == wantState {
			matchedDisp = true
		}
	}
	if !matchedDisp {
		t.Fatalf("persisted dispositions = %+v, want %s=%s", disps, handle, wantState)
	}
	afterRoster, err := rosterSrc.Build(ctx, h.parent)
	testutil.FailErr(t, "build roster after decision", err)
	for _, row := range afterRoster.Rows {
		if row.Name == "builder" && row.Result != nil && row.Result.Handle == handle && row.Result.Disposition != wantState {
			t.Fatalf("roster row not settled after %s: %+v", action, row.Result)
		}
	}
}

func (h *overlayDispositionHarness) recordsWorkerIDForJob(t *testing.T, jobID string) string {
	t.Helper()
	var workerID string
	testutil.FailErr(t, "lookup worker_id for job", h.sqlDB.QueryRowContext(
		t.Context(), `SELECT worker_id FROM worker_rounds WHERE job_id = ? LIMIT 1`, jobID,
	).Scan(&workerID))
	return workerID
}

func TestValidatePromoteTargetsAndWorkspaceRoots(t *testing.T) {
	ctx := t.Context()
	realDir := t.TempDir()
	secondDir := t.TempDir()
	otherDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "linked-root")
	testutil.FailErr(t, "symlink target", os.Symlink(realDir, linkDir))
	missingDir := filepath.Join(t.TempDir(), "gone")
	regularFile := filepath.Join(t.TempDir(), "not-a-dir")
	testutil.FailErr(t, "write regular file", os.WriteFile(regularFile, []byte("x"), 0o600))
	unreadableDir := filepath.Join(regularFile, "child")

	t.Run("two folders untouched missing lands and touched missing fails closed", func(t *testing.T) {
		svc := &MergeService{}
		roots := []projectroot.RootRef{
			{ID: "out", Path: missingDir, Outside: true},
			{ID: "r1", Label: "repo", Path: realDir, IsPrimary: true},
			{ID: "r2", Label: "foreign", Path: missingDir},
		}
		if err := svc.validatePromoteTargets(ctx, "j1", &api.WorkerTask{ID: "j1"}, roots, checkpoint.Manifest{}, false, []string{"only_primary.go"}); err != nil {
			t.Fatalf("validatePromoteTargets(untouched missing) = %v, want nil", err)
		}
		if err := svc.validatePromoteTargets(ctx, "j1", &api.WorkerTask{ID: "j1"}, roots, checkpoint.Manifest{}, false, nil); err != nil {
			t.Fatalf("validatePromoteTargets(empty paths) = %v, want nil", err)
		}
		err := svc.validatePromoteTargets(ctx, "j1", &api.WorkerTask{ID: "j1"}, roots, checkpoint.Manifest{}, false, []string{"@foreign/edit.go"})
		rej := overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetUnavailable.String())
		if rej.Data["root_status"] != "missing" || rej.Data["root_label"] != "foreign" || rej.Data["path"] != missingDir {
			t.Fatalf("missing target data = %+v", rej.Data)
		}
	})

	t.Run("unreadable and non-directory target folders distinguish from missing", func(t *testing.T) {
		svc := &MergeService{}
		err := svc.validatePromoteTargets(ctx, "j-unreadable", &api.WorkerTask{ID: "j-unreadable"}, []projectroot.RootRef{
			{ID: "r1", Label: "repo", Path: unreadableDir, IsPrimary: true},
		}, checkpoint.Manifest{}, false, []string{"a.go"})
		rej := overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetUnavailable.String())
		if rej.Data["root_status"] != "inaccessible" || rej.Data["reason"] == "" {
			t.Fatalf("inaccessible target data = %+v, want root_status=inaccessible with reason", rej.Data)
		}

		err = svc.validatePromoteTargets(ctx, "j-file", &api.WorkerTask{ID: "j-file"}, []projectroot.RootRef{
			{ID: "r1", Label: "repo", Path: regularFile, IsPrimary: true},
		}, checkpoint.Manifest{}, false, []string{"a.go"})
		rej = overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetUnavailable.String())
		if rej.Data["root_status"] != "not a directory" {
			t.Fatalf("not a directory target data = %+v, want root_status='not a directory'", rej.Data)
		}
	})

	t.Run("only touched folders are compared with those of the chat", func(t *testing.T) {
		twoRoots := []projectroot.RootRef{
			{ID: "out", Path: missingDir, Outside: true},
			{ID: "r1", Label: "repo", Path: realDir, IsPrimary: true},
			{ID: "r2", Label: "foreign", Path: secondDir},
		}
		recorded, err := workerWorkspaceRoots(twoRoots[1:])
		testutil.FailErr(t, "record folders", err)
		task := &api.WorkerTask{ID: "j-two", ParentSessionID: "chat-1", WorkspaceRoots: recorded}

		matching := &MergeService{
			SessionRoots: func(context.Context, string) ([]projectroot.RootRef, error) {
				return []projectroot.RootRef{
					{ID: "r1", Label: "repo", Path: linkDir, IsPrimary: true},
					{ID: "r2", Label: "foreign", Path: otherDir},
				}, nil
			},
		}
		if err := matching.validatePromoteTargets(ctx, task.ID, task, twoRoots, checkpoint.Manifest{}, false, []string{"primary.go"}); err != nil {
			t.Fatalf("validatePromoteTargets(untouched folder changed) = %v, want nil", err)
		}

		err = matching.validatePromoteTargets(ctx, task.ID, task, twoRoots, checkpoint.Manifest{}, false, []string{"@foreign/file.go"})
		rej := overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetMismatch.String())
		if rej.Data["root_label"] != "foreign" || rej.Data["path"] != filepath.Clean(secondDir) || rej.Data["requested_path"] != otherDir {
			t.Fatalf("mismatch data = %+v", rej.Data)
		}

		detached := &MergeService{
			SessionRoots: func(context.Context, string) ([]projectroot.RootRef, error) {
				return []projectroot.RootRef{{ID: "r1", Label: "repo", Path: realDir, IsPrimary: true}}, nil
			},
		}
		err = detached.validatePromoteTargets(ctx, task.ID, task, twoRoots, checkpoint.Manifest{}, false, []string{"@foreign/file.go"})
		rej = overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetMismatch.String())
		if rej.Data["requested_path"] != "" {
			t.Fatalf("detached folder has a replacement: %+v", rej.Data)
		}

		withGone := []projectroot.RootRef{twoRoots[1], {ID: "r2", Label: "foreign", Path: missingDir}}
		for name, service := range map[string]*MergeService{"used": {
			SessionRoots: func(context.Context, string) ([]projectroot.RootRef, error) { return withGone, nil },
		}, "detached": detached} {
			err = service.validatePromoteTargets(ctx, task.ID, task, withGone, checkpoint.Manifest{}, false, []string{"@foreign/file.go"})
			rej = overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetUnavailable.String())
			if uses := rej.Data["chat_uses_folder"] == true; uses != (name == "used") || rej.Data["requested_path"] != nil && rej.Data["requested_path"] != "" {
				t.Fatalf("missing folder that is %s: %+v", name, rej.Data)
			}
		}

		errored := &MergeService{
			SessionRoots: func(context.Context, string) ([]projectroot.RootRef, error) {
				return nil, errors.New("session gone")
			},
		}
		err = errored.validatePromoteTargets(ctx, task.ID, task, twoRoots, checkpoint.Manifest{}, false, []string{"primary.go"})
		rej = overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetUnavailable.String())
		if rej.Data["chat_folders_unread"] != true {
			t.Fatalf("session error data = %+v", rej.Data)
		}

		empty := &MergeService{
			SessionRoots: func(context.Context, string) ([]projectroot.RootRef, error) {
				return nil, nil
			},
		}
		err = empty.validatePromoteTargets(ctx, task.ID, task, twoRoots, checkpoint.Manifest{}, false, []string{"primary.go"})
		rej = overlayRequireRejectCode(t, err, policycode.OverlayPromoteTargetMismatch.String())
		if rej.Data["chat_folders_unread"] != nil || rej.Data["requested_path"] != "" {
			t.Fatalf("empty session roots data = %+v", rej.Data)
		}

		if got := workerlane.FirstNonOutsideRoot([]projectroot.RootRef{{ID: "out", Path: realDir, Outside: true}}); got != "" {
			t.Fatalf("FirstNonOutsideRoot(outside only) = %q, want empty", got)
		}
		if got := workerlane.RootLabel(projectroot.RootRef{Path: realDir}); got != filepath.Base(realDir) {
			t.Fatalf("RootLabel(path only) = %q, want %q", got, filepath.Base(realDir))
		}
	})

	t.Run("workspace root conversions validate whole list and reject incomplete entries", func(t *testing.T) {
		if got, err := workerWorkspaceRoots(nil); err != nil || got != nil {
			t.Fatalf("workerWorkspaceRoots(nil) = (%+v, %v), want (nil, nil)", got, err)
		}
		if _, err := workerWorkspaceRoots([]projectroot.RootRef{
			{ID: "r1", Label: "repo", Path: realDir, IsPrimary: true},
			{ID: "r2", Path: " "},
		}); err == nil {
			t.Fatal("expected workerWorkspaceRoots to reject entry missing path")
		}
		if _, err := workerWorkspaceRoots([]projectroot.RootRef{
			{ID: "", Path: realDir, IsPrimary: true},
		}); err == nil {
			t.Fatal("expected workerWorkspaceRoots to reject entry missing id")
		}
		original := []projectroot.RootRef{
			{ID: "r1", Label: "repo", Variable: "main", Path: realDir, IsPrimary: true},
			{ID: "r2", Label: "external", Variable: "data", Path: secondDir, External: true},
			{ID: "r3", Path: otherDir, Outside: true},
		}
		converted, err := workerWorkspaceRoots(original)
		testutil.FailErr(t, "capture workspace", err)
		task := &api.WorkerTask{WorkspaceRoots: converted, WorkspaceRootID: "r1", WorkspacePath: realDir}
		if refs := TaskRootRefs(ctx, task, nil); !reflect.DeepEqual(refs, original) {
			t.Fatalf("restored folders changed roles or paths: %+v", refs)
		}
		task.WorkspaceRoots[1].Path = " "
		if refs := TaskRootRefs(ctx, task, nil); refs != nil {
			t.Fatalf("incomplete record fell back to a partial workspace: %+v", refs)
		}
	})
}

func TestTouchedPromoteRootsFromEffectiveManifest(t *testing.T) {
	realDir := t.TempDir()
	secondDir := t.TempDir()
	twoRoots := []projectroot.RootRef{
		{ID: "r1", Label: "repo", Path: realDir, IsPrimary: true},
		{ID: "r2", Label: "foreign", Path: secondDir},
	}
	eff := checkpoint.Manifest{
		Entries: []checkpoint.ManifestEntry{{Path: layeredfs.QualifiedPath{RootID: "r1", Rel: "a.go"}}},
		PrivateGit: checkpoint.PrivateGitSnapshot{
			Roots: map[string]checkpoint.RootGitRefs{
				"r2": {Refs: map[string]string{"refs/heads/feature": "deadbeef"}},
			},
		},
	}
	got := touchedPromoteRoots(twoRoots, eff, true, nil)
	if len(got) != 2 || got[0].ID != "r1" || got[1].ID != "r2" {
		t.Fatalf("touchedPromoteRoots(effective with secondary git refs) = %+v, want [r1 r2]", got)
	}
	onlyPrimaryRefs := checkpoint.Manifest{
		PrivateGit: checkpoint.PrivateGitSnapshot{
			Refs: map[string]string{"refs/heads/main": "deadbeef"},
		},
	}
	got = touchedPromoteRoots(twoRoots, onlyPrimaryRefs, true, nil)
	if len(got) != 1 || got[0].ID != "r1" {
		t.Fatalf("touchedPromoteRoots(primary git refs only) = %+v, want [r1]", got)
	}
}
