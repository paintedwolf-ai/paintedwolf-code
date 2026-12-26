package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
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
	queue *SQLQueue
	ids   []string
}

func (l overlayPendingSessionLister) ListPendingOverlayPromote(_ context.Context, sessionID string) ([]api.WorkerTask, error) {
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
	return out, nil
}

func (l overlayPendingSessionLister) ListLiveOverlaysForSession(ctx context.Context, sessionID string) ([]api.WorkerTask, error) {
	return l.ListPendingOverlayPromote(ctx, sessionID)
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
	if _, err := AssessPromotePaths3Way(ctx, f.merge, f.parent, &missingBaselineTask, []string{"edit.go"}); err == nil {
		t.Fatal("AssessPromotePaths3Way accepted absent baseline")
	}

	corruptBaseline := filepath.Join(t.TempDir(), "corrupt-baseline.db")
	testutil.FailErr(t, "write corrupt baseline", os.WriteFile(corruptBaseline, []byte("not-a-sqlite-manifest"), 0o600))
	unreadableBaselineTask := *task
	unreadableBaselineTask.WorkspaceBaselinePath = corruptBaseline
	if _, err := AssessPromotePaths3Way(ctx, f.merge, f.parent, &unreadableBaselineTask, []string{"edit.go"}); err == nil {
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
		Reader:           workerops.Reader{Records: records, Jobs: f.svcs.Queue.reads, Decisions: decisions},
		Agents:           prompts.AgentMutationCapable,
		ResumeReadyWaits: func(context.Context) (int, error) { return 0, nil },
		Release:          f.svcs.Queue.ReleaseAdmitted,
		Cancel:           f.svcs.Queue.Cancel,
	}
	f.merge.Names = records
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterWorkerTools", RegisterWorkerTools(reg, WorkerToolDeps{
		Ops: ops, Queue: f.svcs.Queue, Tasks: f.svcs.Queue.reads, Plan: plantest.New(t, plantest.Deps(records)), ComposePrompt: testComposePrompt,
	}))
	testutil.FailErr(t, "RegisterOverlayTools", RegisterOverlayTools(reg, OverlayToolDeps{
		Merge: f.merge, Results: ops,
	}))
	return &overlayDispositionHarness{
		overlaySQLFixture: f,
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
		claimed.WorkspaceRoot = branch
		claimed.WorkspaceBaselinePath = baseline
	}

	if scopeMode == string(api.TaskScopeModeWrite) && len(branchEdits) > 0 {
		comp, err := h.svcs.Queue.store.CompleteJob(
			ctx, jobID, api.WorkerResult{Status: "complete", Summary: "done " + jobID},
			claimed.ClaimToken, api.WorkerMergeStatusPending, false, "", "chk-"+jobID, "",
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

func (h *overlayDispositionHarness) runTool(t *testing.T, toolName, callID string, args map[string]any) (string, error) {
	t.Helper()
	var roster tools.TurnWorkerRoster
	if toolName == InstructWorkerTool && h.ops != nil {
		actor := workerrecords.Actor{SessionID: h.parent, Role: workerrecords.RoleCoordinator, PrincipalID: h.parent}
		aff, err := h.ops.Reader.SessionAffordances(t.Context(), actor, workerops.AffordanceScope{})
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

// Drive results to landed, rejected, and shelved through real coordinator tools
// (promote_overlay, reject_overlay, shelve_overlay, instruct_worker) and reach every typed refusal:
// OVERLAY_PROMOTE_NOT_PENDING, OVERLAY_PROMOTE_NO_PATHS, OVERLAY_REJECT_WORKER_WORKING,
// SHELVE_OVERLAY_NO_CHANGES, RESULT_CHANGES_NOT_ADMITTED, and RESULT_HANDLE_UNKNOWN.
func TestDispositionsLandedRejectedShelvedAndRefusals(t *testing.T) {
	ctx := t.Context()
	h := overlayNewDispositionHarness(t, map[string][]byte{
		"a.go": []byte("package p\nconst A = 1\n"),
		"b.go": []byte("package p\nconst B = 1\n"),
		"c.go": []byte("package p\nconst C = 1\n"),
	})

	// 1. Landed disposition via promote_overlay (addressed by result handle).
	_, _, handleLand := h.createWorkerAndRound(t, "w-land", "implementer", "write", "overlay-land",
		[]string{"a.go"}, map[string][]byte{"a.go": []byte("package p\nconst A = 2\n")})
	_, err := h.runTool(t, "promote_overlay", "call-land", map[string]any{"overlay_id": handleLand})
	testutil.FailErr(t, "promote_overlay landed", err)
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
	_, err = h.runTool(t, "promote_overlay", "call-land-dup", map[string]any{"overlay_id": handleLand})
	overlayRequireRejectCode(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, err = h.merge.PromoteOverlay(ctx, h.parent, "overlay-land", api.PromoteOverlayInput{})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteNotPending.String())

	// 2. Rejected disposition via reject_overlay — primary untouched, child session survives.
	_, childReject, handleReject := h.createWorkerAndRound(t, "w-reject", "implementer", "write", "overlay-reject",
		[]string{"b.go"}, map[string][]byte{"b.go": []byte("package p\nconst B = 99\n")})
	_, err = h.runTool(t, "reject_overlay", "call-reject", map[string]any{"overlay_id": handleReject, "reason": "not needed"})
	testutil.FailErr(t, "reject_overlay", err)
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

	// 3. Shelved disposition via shelve_overlay; a later round via instruct_worker ends shelved state.
	_, _, handleShelve := h.createWorkerAndRound(t, "w-shelve", "implementer", "write", "overlay-shelve",
		[]string{"c.go"}, map[string][]byte{"c.go": []byte("package p\nconst C = 3\n")})
	shelveOut, err := h.runTool(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": handleShelve, "reason": "defer for now"})
	testutil.FailErr(t, "shelve_overlay", err)
	var shelveReceipt map[string]any
	testutil.FailErr(t, "decode shelve receipt", json.Unmarshal([]byte(shelveOut), &shelveReceipt))
	if shelveReceipt["status"] != "shelved" || shelveReceipt["accounted"] != true {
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
	_, err = h.runTool(t, ShelveOverlayTool, "call-shelve-noop", map[string]any{"overlay_id": handleNoChanges, "reason": "empty"})
	overlayRequireRejectCode(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, err = h.merge.PreviewForSession(ctx, h.parent, "overlay-noop", "summary", nil)
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteNotPending.String())

	// 5. RESULT_CHANGES_NOT_ADMITTED: read-only worker result cannot be promoted or shelved.
	_, _, handleReadOnly := h.createWorkerAndRound(t, "w-read", "repo-researcher", "read", "overlay-read", nil, nil)
	_, err = h.runTool(t, "promote_overlay", "call-promote-ro", map[string]any{"overlay_id": handleReadOnly})
	overlayRequireRejectCode(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, err = h.runTool(t, ShelveOverlayTool, "call-shelve-ro", map[string]any{"overlay_id": handleReadOnly, "reason": "nope"})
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

	// 7. RESULT_HANDLE_UNKNOWN: stale/unknown handle rejected across all overlay disposition tools.
	for _, toolName := range []string{"promote_overlay", "reject_overlay", ShelveOverlayTool} {
		_, err = h.runTool(t, toolName, "call-unknown-"+toolName, map[string]any{
			"overlay_id": "result-does-not-exist", "reason": "stale",
		})
		overlayRequireRejectCode(t, err, "RESULT_HANDLE_UNKNOWN")
	}
}

// =============================================================================
// Verification receipts & multi-worker overlay merge plan
// =============================================================================

// Verification receipts name their exact revision and digest, satisfy source
// evidence while current, and stop counting as current once source changes via edit or landing.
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

	var currentRev, currentDigest string
	currentRev, currentDigest = origRev, origDigest

	f.merge.Reports = ChangeReportDeps{
		Messages: func(context.Context, string) ([]api.Message, error) {
			return []api.Message{{
				Role: api.MessageRoleTool,
				ToolResult: &api.ToolResult{
					Content: `{"outcome":"passed"}`,
					Invocation: &api.InvocationReceipt{
						ID:               "overlay-receipt-1",
						Tool:             "verify",
						Status:           api.InvocationStatusCompleted,
						SourceRevision:   origRev,
						SourceRootDigest: origDigest,
						SourceVerdict:    api.SourceVerdictPassed,
					},
				},
			}}, nil
		},
	}
	f.merge.Evidence = SourceEvidenceContext{
		Workspaces: workerworkspace.New(nil, nil, nil),
		SourceRevision: func(context.Context, *api.WorkerTask) workercompletion.SourceRevision {
			return workercompletion.SourceRevision{Revision: currentRev, RootDigest: currentDigest}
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

	// 1. Mutating the branch source advances its revision epoch -> receipt stops counting as current.
	overlayWriteFiles(t, branch, map[string][]byte{
		"calc.go": []byte("package calc\n// edited after verify\nfunc Add(a, b int) int { return a + b + 1 }\n"),
	})
	repochangetest.Publish(t, repochange.Event{ProjectDir: branch, Kind: repochange.WorktreeChanged, Changes: []repochange.WorktreeChange{{Path: "calc.go", Kind: repochange.WorktreeChangeContent}}})
	newRev, newDigest := invocation.SourceRevisionForRoot(branch)
	if newRev == origRev {
		t.Fatal("expected source revision epoch to advance after edit")
	}
	currentRev, currentDigest = newRev, newDigest

	staleRevOut, err := f.merge.PreviewForSession(ctx, f.parent, task.ID, "summary", nil)
	testutil.FailErr(t, "PreviewForSession stale revision", err)
	if staleRevOut.SourceEvidence == nil || staleRevOut.SourceEvidence.Status != workercompletion.EvidenceStatusUnmet {
		t.Fatalf("stale revision evidence = %+v, want unmet after source edit", staleRevOut.SourceEvidence)
	}

	// 2. Changing the root digest (even with original revision) also invalidates the receipt.
	currentRev, currentDigest = origRev, origDigest+"-changed"
	staleDigestOut, err := f.merge.PreviewForSession(ctx, f.parent, task.ID, "summary", nil)
	testutil.FailErr(t, "PreviewForSession stale digest", err)
	if staleDigestOut.SourceEvidence == nil || staleDigestOut.SourceEvidence.Status != workercompletion.EvidenceStatusUnmet {
		t.Fatalf("stale digest evidence = %+v, want unmet after digest change", staleDigestOut.SourceEvidence)
	}
}

type overlayJobNamesMap map[string]workerrecords.JobNames

func (m overlayJobNamesMap) NamesByJob(_ context.Context, jobID string) (workerrecords.JobNames, bool, error) {
	names, ok := m[jobID]
	return names, ok, nil
}

// Multi-worker overlay merge plan (overlayplan.Build / promote_sequence)
// across disjoint and overlapping overlays, ordered promotion, and conflict resolution
// without silent overwrite.
func TestMultiWorkerOverlayMergePlanAndSequencedPromotion(t *testing.T) {
	ctx := t.Context()

	t.Run("disjoint_overlays_follow_promote_sequence", func(t *testing.T) {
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
		f.merge.Sessions = overlayPendingSessionLister{queue: f.svcs.Queue, ids: []string{"overlay-plan-1", "overlay-plan-2"}}

		t1, _ := f.svcs.Queue.reads.Get("overlay-plan-1")
		t2, _ := f.svcs.Queue.reads.Get("overlay-plan-2")
		p1, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-plan-1", "summary", nil)
		testutil.FailErr(t, "preview plan-1", err)
		p2, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-plan-2", "summary", nil)
		testutil.FailErr(t, "preview plan-2", err)

		previews := map[string]overlayplan.PreviewSnapshot{
			"overlay-plan-1": {PromoteOrder: p1.PromoteOrder, PromoteAfter: p1.PromoteAfter, BlockedBy: p1.BlockedBy, CleanPaths: p1.CleanPaths},
			"overlay-plan-2": {PromoteOrder: p2.PromoteOrder, PromoteAfter: p2.PromoteAfter, BlockedBy: p2.BlockedBy, CleanPaths: p2.CleanPaths},
		}
		handleToJob := map[string]string{"r-plan-1": "overlay-plan-1", "r-plan-2": "overlay-plan-2"}
		latest := map[string]overlayplan.LatestResult{
			"overlay-plan-1": {Worker: "w-one", Handle: "r-plan-1", CanPromote: true},
			"overlay-plan-2": {Worker: "w-two", Handle: "r-plan-2", CanPromote: true},
		}
		plan, err := overlayplan.Build(f.parent, []api.WorkerTask{*t1, *t2}, overlayplan.Inputs{
			Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
				snap, ok := previews[jobID]
				return snap, ok
			},
			Latest: latest,
			ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
				return f.merge.ResultFiles(ctx, &task)
			},
		})
		testutil.FailErr(t, "build overlay merge plan", err)
		if plan.PendingCount != 2 || len(plan.PromoteSequence) != 2 {
			t.Fatalf("disjoint overlay_merge_plan = %+v, want 2 pending in promote_sequence", plan)
		}

		// Follow promote_sequence in order; both overlays land cleanly.
		for _, handle := range plan.PromoteSequence {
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

	t.Run("overlapping_overlays_order_and_explicit_resolution", func(t *testing.T) {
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
		f.merge.Sessions = overlayPendingSessionLister{queue: f.svcs.Queue, ids: []string{"overlay-ov-1", "overlay-ov-2"}}
		f.merge.Names = overlayJobNamesMap{
			"overlay-ov-1": {Worker: "w-ov-1", Handle: "r-ov-1"},
			"overlay-ov-2": {Worker: "w-ov-2", Handle: "r-ov-2"},
		}

		t1, _ := f.svcs.Queue.reads.Get("overlay-ov-1")
		t2, _ := f.svcs.Queue.reads.Get("overlay-ov-2")
		p1, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-ov-1", "summary", nil)
		testutil.FailErr(t, "preview ov-1", err)
		p2, err := f.merge.PreviewForSession(ctx, f.parent, "overlay-ov-2", "summary", nil)
		testutil.FailErr(t, "preview ov-2", err)
		if p1.PromoteOrder != api.WorkerPromoteOrderCleanIfFirst || len(p1.BlockedBy) != 1 || p1.BlockedBy[0] != "r-ov-2" {
			t.Fatalf("ov-1 preview order = (%q, blocked_by=%v), want clean_if_first blocked_by [r-ov-2]", p1.PromoteOrder, p1.BlockedBy)
		}

		previews := map[string]overlayplan.PreviewSnapshot{
			"overlay-ov-1": {PromoteOrder: p1.PromoteOrder, PromoteAfter: p1.PromoteAfter, BlockedBy: []string{"overlay-ov-2"}, CleanPaths: p1.CleanPaths},
			"overlay-ov-2": {PromoteOrder: p2.PromoteOrder, PromoteAfter: p2.PromoteAfter, BlockedBy: []string{"overlay-ov-1"}, CleanPaths: p2.CleanPaths},
		}
		handleToJob := map[string]string{"r-ov-1": "overlay-ov-1", "r-ov-2": "overlay-ov-2"}
		latest := map[string]overlayplan.LatestResult{
			"overlay-ov-1": {Worker: "w-ov-1", Handle: "r-ov-1", CanPromote: true},
			"overlay-ov-2": {Worker: "w-ov-2", Handle: "r-ov-2", CanPromote: true},
		}
		plan, err := overlayplan.Build(f.parent, []api.WorkerTask{*t1, *t2}, overlayplan.Inputs{
			Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
				snap, ok := previews[jobID]
				return snap, ok
			},
			Latest: latest,
			ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
				return f.merge.ResultFiles(ctx, &task)
			},
		})
		testutil.FailErr(t, "build overlay merge plan", err)
		if plan.PendingCount != 2 || len(plan.PromoteSequence) != 2 {
			t.Fatalf("overlapping overlay_merge_plan = %+v, want 2 pending in promote_sequence", plan)
		}

		// Step 1: First overlay in promote_sequence lands cleanly.
		firstJob := handleToJob[plan.PromoteSequence[0]]
		secondJob := handleToJob[plan.PromoteSequence[1]]
		out1, err := f.merge.PromoteOverlay(ctx, f.parent, firstJob, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote first in sequence", err)
		if out1.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("first status = %q, want merged", out1.Status)
		}
		afterFirstHash := overlayHashTree(t, f.primary)

		// Step 2: Second overlay conflicts — never silently overwrites first overlay's bytes.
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

type multiRoundPlanFixture struct {
	dir     string
	sqlDB   *db.Store
	q       *SQLQueue
	svcs    SQLServices
	records *workerrecords.Store
	merge   *MergeService
	roster  workerroster.Source
	coord   workerrecords.Actor
}

func newMultiRoundPlanFixture(t *testing.T, seed map[string][]byte) *multiRoundPlanFixture {
	t.Helper()
	dir := t.TempDir()
	overlayWriteFiles(t, dir, seed)
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	svcs := NewSQLServices(sqlDB, 4)
	q := svcs.Queue
	dataDir := testbaseline.DataDir(t, sqlDB)
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	lanes := &WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q.reads)}
	q.Branches.SetWorkerLanes(lanes)
	merge := &MergeService{
		Lanes:     lanes,
		Queue:     q.reads,
		Branches:  q.Branches,
		Store:     svcs.Promotions,
		DataDir:   dataDir,
		Workspace: manager,
		Names:     records,
	}
	reader := workerops.NewReader(records, q.reads, nil, nil)
	return &multiRoundPlanFixture{
		dir:     dir,
		sqlDB:   sqlDB,
		q:       q,
		svcs:    svcs,
		records: records,
		merge:   merge,
		roster:  workerroster.Source{Reader: reader},
		coord:   workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
	}
}

func (f *multiRoundPlanFixture) createWorker(t *testing.T, name string) string {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	childID := "child-" + name
	_, err := f.sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, childID, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child "+childID, err)
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: "write", ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker "+name, err)
	return w.WorkerID
}

func (f *multiRoundPlanFixture) runRound(
	t *testing.T,
	workerID, childID, jobID string,
	edits map[string][]byte,
	reportedPaths []string,
	stop bool,
) (*api.WorkerTask, string) {
	t.Helper()
	ctx := t.Context()
	_, err := f.q.Enqueue(ctx, api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: childID,
		WorkspacePath: f.dir, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: "edit", Brief: "edit",
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
	_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit "+jobID, err)
	claimed, err := f.q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim "+jobID, err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	branch, err := f.q.Branches.ClaimWorkerBranch(ctx, jobID)
	testutil.FailErr(t, "branch "+jobID, err)
	branch.ClaimToken = claimed.ClaimToken
	overlayWriteFiles(t, branch.WorkspaceRoot, edits)
	if stop {
		testutil.FailErr(t, "cancel "+jobID, f.q.Cancel(ctx, jobID, nil))
	} else {
		won, err := f.q.Complete(ctx, branch, api.WorkerResult{
			Status:       "complete",
			Summary:      "done",
			ChangeReport: &api.WorkerChangeReport{ChangedPaths: reportedPaths},
		})
		if err != nil || !won {
			t.Fatalf("complete %s: won=%v err=%v", jobID, won, err)
		}
	}
	testutil.FailErr(t, "deliver "+jobID, f.q.MarkOutcomeDelivered(ctx, jobID))
	settled, ok := f.q.reads.Get(jobID)
	if !ok || settled == nil {
		t.Fatalf("read settled %s: ok=%v", jobID, ok)
	}
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(settled, "")
	testutil.FailErr(t, "open checkpoint "+jobID, err)
	if !hasCP || manifest.CheckpointID == "" {
		t.Fatalf("expected checkpoint for %s", jobID)
	}
	resStatus := "complete"
	if stop {
		resStatus = "canceled"
	}
	_, err = f.sqlDB.ExecContext(ctx,
		`INSERT OR IGNORE INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, ?, ?)`,
		"res-"+jobID, jobID, resStatus, timelayout.Format(time.Now().UTC()),
	)
	testutil.FailErr(t, "insert result "+jobID, err)
	return settled, overlaySingleResultID(t, f.sqlDB, jobID)
}

func TestMergePlanMatchesLandingAcrossMultiRoundAndStalePrerequisites(t *testing.T) {
	t.Run("two_rounds_with_different_files_and_second_worker", func(t *testing.T) {
		ctx := t.Context()
		f := newMultiRoundPlanFixture(t, map[string][]byte{
			"x.go": []byte("package p\nconst X = 0\n"),
			"y.go": []byte("package p\nconst Y = 0\n"),
		})
		wA := f.createWorker(t, "worker-a")
		wB := f.createWorker(t, "worker-b")

		// Worker A round 1 changes x.go; round 2 changes only y.go and reports only y.go.
		tA1, _ := f.runRound(t, wA, "child-worker-a", "job-a1", map[string][]byte{
			"x.go": []byte("package p\nconst X = 1\n"),
		}, []string{"x.go"}, false)
		tA2, resA2 := f.runRound(t, wA, "child-worker-a", "job-a2", map[string][]byte{
			"y.go": []byte("package p\nconst Y = 2\n"),
		}, []string{"y.go"}, false)
		// Worker B changes x.go.
		tB1, resB1 := f.runRound(t, wB, "child-worker-b", "job-b1", map[string][]byte{
			"x.go": []byte("package p\nconst X = 9\n"),
		}, []string{"x.go"}, false)

		latest, err := f.roster.LatestResults(ctx, "coord")
		testutil.FailErr(t, "LatestResults", err)
		plan, err := overlayplan.Build("coord", []api.WorkerTask{*tA1, *tA2, *tB1}, overlayplan.Inputs{
			Latest: latest,
			ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
				return f.merge.ResultFiles(ctx, &task)
			},
			Prerequisite: func(jobID string) (overlayplan.PrerequisiteResolution, error) {
				return f.roster.ResolvePrerequisite(ctx, "coord", jobID, latest)
			},
		})
		testutil.FailErr(t, "overlayplan.Build", err)

		var entryA api.OverlayMergePlanEntry
		for _, e := range plan.Entries {
			if e.OverlayID == resA2 {
				entryA = e
			}
		}
		if !slices.Equal(entryA.ChangedPaths, []string{"x.go", "y.go"}) {
			t.Fatalf("plan paths for worker A round 2 = %v, want [x.go y.go]", entryA.ChangedPaths)
		}
		wantShared := []string{resA2, resB1}
		slices.Sort(wantShared)
		if len(plan.SharedPaths) != 1 || plan.SharedPaths[0].Path != "x.go" || !slices.Equal(plan.SharedPaths[0].OverlayIDs, wantShared) {
			t.Fatalf("shared_paths = %+v, want x.go shared by %v", plan.SharedPaths, wantShared)
		}

		// Verify landing A round 2 actually writes both x.go and y.go.
		out, err := f.merge.PromoteOverlay(ctx, "coord", "job-a2", api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote job-a2", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote status = %q, want merged", out.Status)
		}
		gotX, err := os.ReadFile(filepath.Join(f.dir, "x.go"))
		testutil.FailErr(t, "read x.go", err)
		gotY, err := os.ReadFile(filepath.Join(f.dir, "y.go"))
		testutil.FailErr(t, "read y.go", err)
		if string(gotX) != "package p\nconst X = 1\n" || string(gotY) != "package p\nconst Y = 2\n" {
			t.Fatalf("landed files x=%q y=%q, want both round 1 and round 2 edits", string(gotX), string(gotY))
		}
	})

	for _, stopB2 := range []bool{false, true} {
		name := "stored_order_older_than_newer_complete_round"
		if stopB2 {
			name = "stored_order_older_than_newer_stopped_round"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newMultiRoundPlanFixture(t, map[string][]byte{
				"a.go":  []byte("package p\nconst A = 0\n"),
				"b1.go": []byte("package p\nconst B1 = 0\n"),
				"b2.go": []byte("package p\nconst B2 = 0\n"),
			})
			wA := f.createWorker(t, "worker-a")
			wB := f.createWorker(t, "worker-b")

			tB1, _ := f.runRound(t, wB, "child-worker-b", "job-b1", map[string][]byte{
				"b1.go": []byte("package p\nconst B1 = 1\n"),
			}, []string{"b1.go"}, false)
			tA1, resA1 := f.runRound(t, wA, "child-worker-a", "job-a1", map[string][]byte{
				"a.go": []byte("package p\nconst A = 1\n"),
			}, []string{"a.go"}, false)
			// B now has a newer round (complete or stopped) carrying B's round 1.
			tB2, resB2 := f.runRound(t, wB, "child-worker-b", "job-b2", map[string][]byte{
				"b2.go": []byte("package p\nconst B2 = 2\n"),
			}, []string{"b2.go"}, stopB2)

			latest, err := f.roster.LatestResults(ctx, "coord")
			testutil.FailErr(t, "LatestResults", err)
			plan, err := overlayplan.Build("coord", []api.WorkerTask{*tA1, *tB1, *tB2}, overlayplan.Inputs{
				Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
					if jobID == "job-a1" {
						return overlayplan.PreviewSnapshot{
							PromoteOrder: api.WorkerPromoteOrderCleanAfter,
							PromoteAfter: []string{"job-b1"},
						}, true
					}
					return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
				},
				Latest: latest,
				ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
					return f.merge.ResultFiles(ctx, &task)
				},
				Prerequisite: func(jobID string) (overlayplan.PrerequisiteResolution, error) {
					return f.roster.ResolvePrerequisite(ctx, "coord", jobID, latest)
				},
			})
			testutil.FailErr(t, "overlayplan.Build", err)

			var entryA, entryB api.OverlayMergePlanEntry
			for _, e := range plan.Entries {
				switch e.OverlayID {
				case resA1:
					entryA = e
				case resB2:
					entryB = e
				}
			}
			if !slices.Equal(entryB.ChangedPaths, []string{"b1.go", "b2.go"}) {
				t.Fatalf("B round 2 composed paths = %v, want [b1.go b2.go]", entryB.ChangedPaths)
			}
			if !slices.Equal(entryA.PromoteAfter, []string{resB2}) {
				t.Fatalf("A PromoteAfter = %v, want [%s]", entryA.PromoteAfter, resB2)
			}
			if stopB2 {
				if len(plan.PromoteSequence) != 0 {
					t.Fatalf("promote_sequence = %v, want empty when B's newer carrying round is stopped", plan.PromoteSequence)
				}
				return
			}
			if !slices.Equal(plan.PromoteSequence, []string{resB2, resA1}) {
				t.Fatalf("promote_sequence = %v, want [%s %s]", plan.PromoteSequence, resB2, resA1)
			}
			handleToJob := map[string]string{resB2: "job-b2", resA1: "job-a1"}
			for _, handle := range plan.PromoteSequence {
				out, err := f.merge.PromoteOverlay(ctx, "coord", handleToJob[handle], api.PromoteOverlayInput{})
				testutil.FailErr(t, "promote "+handle, err)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("promote %s status = %q, want merged", handle, out.Status)
				}
			}
			gotB1, _ := os.ReadFile(filepath.Join(f.dir, "b1.go"))
			gotB2, _ := os.ReadFile(filepath.Join(f.dir, "b2.go"))
			gotA, _ := os.ReadFile(filepath.Join(f.dir, "a.go"))
			if string(gotB1) != "package p\nconst B1 = 1\n" || string(gotB2) != "package p\nconst B2 = 2\n" || string(gotA) != "package p\nconst A = 1\n" {
				t.Fatalf("landed files mismatch: b1=%q b2=%q a=%q", string(gotB1), string(gotB2), string(gotA))
			}
		})
	}

	t.Run("landed_sibling_invalidates_stale_preview_compared_with_fresh_preview", testMergePlanLandedSiblingInvalidatesStalePreview)
}

func testMergePlanLandedSiblingInvalidatesStalePreview(t *testing.T) {
	for _, tc := range []struct {
		name string
		snap overlayplan.PreviewSnapshot
	}{
		{name: "blocked_by", snap: overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-b1"}}},
		{name: "promote_after", snap: overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"job-b1"}}},
		{name: "sequential", snap: overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderSequential, PromoteAfter: []string{"job-b1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newMultiRoundPlanFixture(t, map[string][]byte{
				"shared.go": []byte("package p\nconst Shared = \"base\"\n"),
			})
			wA := f.createWorker(t, "worker-a")
			wB := f.createWorker(t, "worker-b")
			tA, resA := f.runRound(t, wA, "child-worker-a", "job-a1", map[string][]byte{
				"shared.go": []byte("package p\nconst Shared = \"from-a\"\n"),
			}, []string{"shared.go"}, false)
			_, resB := f.runRound(t, wB, "child-worker-b", "job-b1", map[string][]byte{
				"shared.go": []byte("package p\nconst Shared = \"from-b\"\n"),
			}, []string{"shared.go"}, false)

			// Land B and mark its disposition landed.
			outB, err := f.merge.PromoteOverlay(ctx, "coord", "job-b1", api.PromoteOverlayInput{})
			testutil.FailErr(t, "promote B", err)
			if outB.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promote B status = %q, want merged", outB.Status)
			}
			var landedID string
			if err := f.sqlDB.QueryRowContext(ctx, `SELECT id FROM landed_changes WHERE worker_job_id = ?`, "job-b1").Scan(&landedID); err != nil {
				landedID = "landed-b1"
				_, err = f.sqlDB.ExecContext(ctx, `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES (?, 'job-b1', ?, ?)`, landedID, f.dir, timelayout.Format(time.Now().UTC()))
				testutil.FailErr(t, "insert landed change B", err)
			}
			_, err = f.records.SetChange(ctx, f.coord, workerrecords.Op{ID: "land-b1"}, resB, workerrecords.Change{
				State:          workerrecords.ChangeLanded,
				LandedChangeID: landedID,
			})
			if err != nil && !errors.Is(err, workerrecords.ErrDispositionFinal) {
				testutil.FailErr(t, "mark B landed", err)
			}

			// Plan with A's pre-landing preview must mark A stale and withhold recommendation.
			latest, err := f.roster.LatestResults(ctx, "coord")
			testutil.FailErr(t, "LatestResults", err)
			plan, err := overlayplan.Build("coord", []api.WorkerTask{*tA}, overlayplan.Inputs{
				Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
					if jobID == "job-a1" {
						return tc.snap, true
					}
					return overlayplan.PreviewSnapshot{}, false
				},
				Latest: latest,
				ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
					return f.merge.ResultFiles(ctx, &task)
				},
				Prerequisite: func(jobID string) (overlayplan.PrerequisiteResolution, error) {
					return f.roster.ResolvePrerequisite(ctx, "coord", jobID, latest)
				},
			})
			testutil.FailErr(t, "overlayplan.Build", err)
			if len(plan.Entries) != 1 || plan.Entries[0].OverlayID != resA || !plan.Entries[0].PreviewStale {
				t.Fatalf("%s: plan entry = %+v, want PreviewStale=true", tc.name, plan.Entries)
			}
			if len(plan.PromoteSequence) != 0 {
				t.Fatalf("%s: promote_sequence = %v, want empty until re-previewed", tc.name, plan.PromoteSequence)
			}

			// Compare with what a fresh preview of A actually says after B landed: conflict on shared.go.
			fresh, err := f.merge.PreviewForSession(ctx, "coord", "job-a1", "summary", nil)
			testutil.FailErr(t, "fresh preview A", err)
			hasSharedConflict := false
			for _, c := range fresh.Conflicts {
				if c.Path == "shared.go" {
					hasSharedConflict = true
					break
				}
			}
			if !hasSharedConflict {
				t.Fatalf("%s: fresh preview conflicts = %+v, want shared.go conflict after B landed", tc.name, fresh.Conflicts)
			}
		})
	}
}

func TestUndecidedWorkerOverlaysViewMatchesHasUndecidedOverlayAcrossEveryStatus(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, store, "parent-matrix", testdbseed.DefaultProjectID)
	q := NewSQLServices(store, 1).Queue

	type variant struct {
		name        string
		scopeJSON   string
		relpath     string
		mergeStatus string
		eligible    bool
	}
	variants := []variant{
		{name: "write_folder_pending", scopeJSON: `{"mode":"write","paths":["a.go"]}`, relpath: "worker-branches/b1", mergeStatus: "pending", eligible: true},
		{name: "write_folder_no_changes", scopeJSON: `{"mode":"write","paths":["a.go"]}`, relpath: "worker-branches/b2", mergeStatus: "", eligible: false},
		{name: "read_folder_pending", scopeJSON: `{"mode":"read","paths":["a.go"]}`, relpath: "worker-branches/b3", mergeStatus: "pending", eligible: false},
		{name: "write_no_folder_pending", scopeJSON: `{"mode":"write","paths":["a.go"]}`, relpath: "", mergeStatus: "pending", eligible: false},
	}

	now := timelayout.Format(time.Now().UTC())
	type seeded struct {
		id   string
		want bool
	}
	var cases []seeded
	for _, status := range api.AllWorkerStatusValues() {
		for _, v := range variants {
			id := fmt.Sprintf("job-%s-%s", status, v.name)
			_, err := store.ExecContext(ctx, `
				INSERT INTO worker_jobs (
					id, project_id, parent_session_id, agent_type, status,
					scope_json, workspace_path, workspace_relpath,
					merge_status, prompt, brief, created_at
				) VALUES (?, ?, 'parent-matrix', 'implementer', ?, ?, '/repo', ?, ?, 'p', 'b', ?)`,
				id, testdbseed.DefaultProjectID, string(status), v.scopeJSON, v.relpath, v.mergeStatus, now,
			)
			testutil.FailErr(t, "seed "+id, err)
			cases = append(cases, seeded{id: id, want: status.IsTerminal() && v.eligible})
		}
	}

	rows, err := store.QueryContext(ctx, `SELECT id FROM undecided_worker_overlays`)
	testutil.FailErr(t, "query undecided_worker_overlays", err)
	defer func() { _ = rows.Close() }()
	inView := make(map[string]bool)
	for rows.Next() {
		var id string
		testutil.FailErr(t, "scan view id", rows.Scan(&id))
		inView[id] = true
	}
	testutil.FailErr(t, "rows err", rows.Err())

	for _, tc := range cases {
		task, ok := q.reads.Get(tc.id)
		if !ok || task == nil {
			t.Fatalf("Get(%s) missing", tc.id)
		}
		gotMethod := task.HasLandableOverlay()
		gotView := inView[tc.id]
		if gotView != tc.want || gotMethod != tc.want {
			t.Errorf("%s: view=%v HasLandableOverlay=%v, want %v", tc.id, gotView, gotMethod, tc.want)
		}
	}
}

func TestHeldWaitingWorkerWithSamePathExcludedFromUndecidedOverlays(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, store, "parent-shared", testdbseed.DefaultProjectID)
	q := NewSQLServices(store, 1).Queue
	now := timelayout.Format(time.Now().UTC())
	scopeJSON := `{"mode":"write","paths":["shared.go"]}`

	for _, row := range []struct {
		id     string
		status api.WorkerStatus
		rel    string
	}{
		{id: "job-finished", status: api.WorkerStatusComplete, rel: "worker-branches/done"},
		{id: "job-waiting", status: api.WorkerStatusHeld, rel: "worker-branches/waiting"},
	} {
		_, err := store.ExecContext(ctx, `
			INSERT INTO worker_jobs (
				id, project_id, parent_session_id, agent_type, status,
				scope_json, workspace_path, workspace_relpath,
				merge_status, prompt, brief, created_at
			) VALUES (?, ?, 'parent-shared', 'implementer', ?, ?, '/repo', ?, 'pending', 'p', 'b', ?)`,
			row.id, testdbseed.DefaultProjectID, string(row.status), scopeJSON, row.rel, now,
		)
		testutil.FailErr(t, "seed "+row.id, err)
	}

	finished, ok := q.reads.Get("job-finished")
	if !ok || !finished.HasLandableOverlay() {
		t.Fatalf("expected finished worker to have landable overlay, got ok=%v task=%+v", ok, finished)
	}
	waiting, ok := q.reads.Get("job-waiting")
	if !ok || waiting.HasLandableOverlay() {
		t.Fatalf("expected held waiting worker not to have landable overlay, got ok=%v task=%+v", ok, waiting)
	}

	pending, err := q.reads.ListPendingOverlayPromote(ctx, "parent-shared")
	testutil.FailErr(t, "ListPendingOverlayPromote", err)
	if len(pending) != 1 || pending[0].ID != "job-finished" {
		t.Fatalf("ListPendingOverlayPromote = %+v, want only [job-finished]", pending)
	}

	// BeginWorkerJobMergeApply must refuse the held waiting worker.
	n, err := db.New(store).BeginWorkerJobMergeApply(ctx, db.BeginWorkerJobMergeApplyParams{
		ClaimToken:     db.NullString("tok-1"),
		HeartbeatAt:    db.NullString(now),
		LeaseExpiresAt: db.NullString(now),
		ID:             "job-waiting",
	})
	testutil.FailErr(t, "BeginWorkerJobMergeApply waiting", err)
	if n != 0 {
		t.Fatalf("BeginWorkerJobMergeApply claimed held waiting worker (rows=%d), want 0", n)
	}
}

// TestShelvedOverlaysAcrossTerminalStatusesNotWaitingButLandable verifies that
// shelving a complete, failed, or canceled worker's result through workerrecords
// (leaving merge_status = 'pending') removes it from undecided_worker_overlays
// and ListPendingOverlayPromote while keeping it in landable_worker_overlays so
// BeginWorkerJobMergeApply can still land it.
func TestShelvedOverlaysAcrossTerminalStatusesNotWaitingButLandable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, status := range []api.WorkerStatus{api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			store := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, store, "parent-shelve", testdbseed.DefaultProjectID)
			testdbseed.InsertChildSession(t, store, "child-shelve", "parent-shelve")
			svcs := NewSQLServices(store, 1)
			records := workerrecords.New(store)
			actor := workerrecords.Actor{SessionID: "parent-shelve", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-shelve"}
			w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
				Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "child-shelve",
			})
			testutil.FailErr(t, "CreateWorker", err)

			now := timelayout.Format(time.Now().UTC())
			jobID := "job-shelve-" + string(status)
			resID := "res-shelve-" + string(status)
			_, err = store.ExecContext(ctx, `
				INSERT INTO worker_jobs (
					id, project_id, parent_session_id, child_session_id, agent_type, status,
					scope_json, workspace_path, workspace_relpath,
					merge_status, prompt, brief, created_at
				) VALUES (?, ?, 'parent-shelve', 'child-shelve', 'implementer', 'running', '{"mode":"write"}', '/repo', 'worker-branches/shelved', 'pending', 'p', 'b', ?)`,
				jobID, testdbseed.DefaultProjectID, now,
			)
			testutil.FailErr(t, "seed job", err)
			_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{
				JobID: jobID, ExecutionTarget: "local", Instruction: "do work",
			})
			testutil.FailErr(t, "AdmitRound", err)
			_, err = store.ExecContext(ctx, `UPDATE worker_jobs SET status = ? WHERE id = ?`, string(status), jobID)
			testutil.FailErr(t, "finish job", err)
			_, err = store.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES (?, ?, ?, '{"status":"complete"}', ?)`, resID, jobID, string(status), now)
			testutil.FailErr(t, "insert result", err)
			_, err = store.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = 'cp-1' WHERE job_id = ?`, now, jobID)
			testutil.FailErr(t, "settle round", err)

			// Before shelving: in both undecided_worker_overlays and landable_worker_overlays.
			pending, err := svcs.Tasks.ListPendingOverlayPromote(ctx, "parent-shelve")
			testutil.FailErr(t, "ListPendingOverlayPromote before shelve", err)
			if len(pending) != 1 || pending[0].ID != jobID {
				t.Fatalf("before shelve: pending = %+v, want [%s]", pending, jobID)
			}
			landableBefore, err := svcs.Promotions.ListLandableOverlays(ctx)
			testutil.FailErr(t, "ListLandableOverlays before shelve", err)
			if len(landableBefore) != 1 || landableBefore[0].JobID != jobID {
				t.Fatalf("before shelve: landable = %+v, want [%s]", landableBefore, jobID)
			}

			// Shelve through the real workerrecords operation (merge_status stays 'pending').
			_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "shelve"}, resID, workerrecords.Change{
				State: workerrecords.ChangeShelved, ShelveReason: "deferred",
			})
			testutil.FailErr(t, "SetChange shelved", err)

			// After shelving: excluded from undecided_worker_overlays and ListPendingOverlayPromote,
			// but preserved in ListLandableOverlays so restart restores the same ready card.
			pending, err = svcs.Tasks.ListPendingOverlayPromote(ctx, "parent-shelve")
			testutil.FailErr(t, "ListPendingOverlayPromote after shelve", err)
			if len(pending) != 0 {
				t.Fatalf("after shelve: pending = %+v, want empty", pending)
			}
			landableAfter, err := svcs.Promotions.ListLandableOverlays(ctx)
			testutil.FailErr(t, "ListLandableOverlays after shelve", err)
			if len(landableAfter) != 1 || landableAfter[0].JobID != jobID {
				t.Fatalf("after shelve: landable = %+v, want [%s] (same ready card across restart)", landableAfter, jobID)
			}
			var inUndecided, inLandable int
			testutil.FailErr(t, "count undecided", store.QueryRowContext(ctx, `SELECT COUNT(*) FROM undecided_worker_overlays WHERE id = ?`, jobID).Scan(&inUndecided))
			testutil.FailErr(t, "count landable", store.QueryRowContext(ctx, `SELECT COUNT(*) FROM landable_worker_overlays WHERE id = ?`, jobID).Scan(&inLandable))
			if inUndecided != 0 || inLandable != 1 {
				t.Fatalf("after shelve: inUndecided=%d inLandable=%d, want 0 and 1", inUndecided, inLandable)
			}

			// Shelved overlay can still be claimed for landing via BeginWorkerJobMergeApply.
			n, err := db.New(store).BeginWorkerJobMergeApply(ctx, db.BeginWorkerJobMergeApplyParams{
				ClaimToken:     db.NullString("tok-land"),
				HeartbeatAt:    db.NullString(now),
				LeaseExpiresAt: db.NullString(now),
				ID:             jobID,
			})
			testutil.FailErr(t, "BeginWorkerJobMergeApply shelved", err)
			if n != 1 {
				t.Fatalf("BeginWorkerJobMergeApply on shelved overlay claimed %d rows, want 1", n)
			}

			// Landed and rejected overlays are excluded from ListLandableOverlays (no ready card after restart).
			for _, settledMerge := range []string{"merged", "rejected"} {
				_, err = store.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = ? WHERE id = ?`, settledMerge, jobID)
				testutil.FailErr(t, "mark "+settledMerge, err)
				landableSettled, err := svcs.Promotions.ListLandableOverlays(ctx)
				testutil.FailErr(t, "ListLandableOverlays after "+settledMerge, err)
				if len(landableSettled) != 0 {
					t.Fatalf("after %s: landable = %+v, want empty", settledMerge, landableSettled)
				}
			}
		})
	}
}
