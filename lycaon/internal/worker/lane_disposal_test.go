package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *workerToolsFixture) changeStates(t *testing.T) map[string]workerrecords.Disposition {
	t.Helper()
	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	out := map[string]workerrecords.Disposition{}
	for _, d := range ds {
		out[d.ResultID] = d
	}
	return out
}

// A worker's later rounds carry an earlier round's changes in its lane, so
// rejecting the earlier result rejects the later ones; while a later round
// still runs, the rejection is refused.
func TestRejectionReachesLaterRoundsOfTheLane(t *testing.T) {
	f := newWorkerToolsFixture(t)
	merge := &MergeService{Queue: f.queue.reads, Branches: f.queue.Branches, Store: f.promotions, DataDir: t.TempDir()}
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "checkpoint-2")
	f.deliverWith(t, "job-3", "")
	storeDir := filepath.Join(enginepaths.WorkerRecoveryRootUnder(testbaseline.DataDir(t, f.db)), "checkpoints")
	cpStore, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open checkpoint store", err)
	testutil.FailErr(t, "publish checkpoint-1", cpStore.PublishComposedManifest(t.Context(), checkpoint.Manifest{
		FormatVersion: checkpoint.FormatVersion, CheckpointID: "checkpoint-1", WorkerID: f.workerID,
	}, nil))
	testutil.FailErr(t, "publish checkpoint-2", cpStore.PublishComposedManifest(t.Context(), checkpoint.Manifest{
		FormatVersion: checkpoint.FormatVersion, CheckpointID: "checkpoint-2", WorkerID: f.workerID,
		ParentCheckpoints: []string{"checkpoint-1"},
	}, nil))
	laneRoot := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "lane.1")
	testutil.FailErr(t, "save lane job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(laneRoot), workspace.JobMeta{
		Roots:                     []workspace.JobMetaRoot{{ID: "root", Path: t.TempDir(), Label: "root", IsPrimary: true}},
		CheckpointStoreDir:        storeDir,
		LastPublishedCheckpointID: "checkpoint-2",
	}))

	testutil.FailErr(t, "insert running round", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-4", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "survey", Brief: "survey",
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-4"}, f.workerID, workerrecords.RoundSpec{JobID: "job-4", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit running round", err)
	_, err = merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
	wantReject(t, err, policycode.OverlayRejectWorkerWorking.String())
	if states := f.changeStates(t); len(states) != 0 {
		t.Fatalf("refused rejection disposed results: %+v", states)
	}

	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(timelayout.Format(time.Now().UTC())), JobID: "job-4"})
	if err != nil || n != 1 {
		t.Fatalf("settle running round: n=%d err=%v", n, err)
	}
	out, err := merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
	testutil.FailErr(t, "reject", err)
	if len(out.Later) != 1 || out.Later[0] != "job-2" {
		t.Fatalf("later rounds rejected = %v", out.Later)
	}
	states := f.changeStates(t)
	for _, id := range []string{"result-job-1", "result-job-2"} {
		if states[id].ChangeState != workerrecords.ChangeRejected || states[id].AccountedAt == "" {
			t.Fatalf("%s = %+v", id, states[id])
		}
	}
	if task, ok := f.queue.reads.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusRejected {
		t.Fatalf("job-2 = %+v", task)
	}
}

// Shelving a result sets aside the earlier pending changes its lane carried.
func TestShelvingCarriesEarlierPendingChanges(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "")
	f.deliverWith(t, "job-3", "checkpoint-3")
	_, err := f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": "result-job-3", "reason": "later"})
	testutil.FailErr(t, "shelve", err)
	states := f.changeStates(t)
	for _, id := range []string{"result-job-1", "result-job-3"} {
		if states[id].ChangeState != workerrecords.ChangeShelved || states[id].AccountedAt == "" {
			t.Fatalf("%s = %+v", id, states[id])
		}
	}
	if _, ok := states["result-job-2"]; ok {
		t.Fatalf("a round without changes was shelved: %+v", states["result-job-2"])
	}
}

func (f *workerToolsFixture) claimRound(t *testing.T, jobID string) *api.WorkerTask {
	t.Helper()
	testutil.FailErr(t, "insert job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "fix", Brief: "fix", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	claimed, err := f.queue.store.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}, 0, nil)
	testutil.FailErr(t, "claim", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	return claimed
}

// A write round that fails or is stopped keeps the changes its branch
// published under its result, which then admits the change tools; one
// without changes is aborted.
func TestEndedRoundsKeepTheirChanges(t *testing.T) {
	f := newWorkerToolsFixture(t)
	claimed := f.claimRound(t, "job-1")
	won, _, err := f.queue.store.FailJob(t.Context(), claimed, "limit", nil, keptChanges{checkpointID: "checkpoint-1"}, "")
	if err != nil || !won {
		t.Fatalf("fail: won=%v err=%v", won, err)
	}
	if task, ok := f.queue.reads.Get("job-1"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("failed round = %+v", task)
	}
	var resultID string
	testutil.FailErr(t, "read result", f.db.QueryRowContext(t.Context(), `SELECT id FROM worker_results WHERE worker_job_id = 'job-1'`).Scan(&resultID))
	_, err = f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": resultID, "reason": "later"})
	testutil.FailErr(t, "shelve the failed round's changes", err)
	testutil.FailErr(t, "deliver job-1 outcome", f.queue.MarkOutcomeDelivered(t.Context(), "job-1"))

	f.claimRound(t, "job-2")
	won, err = f.queue.store.CancelJob(t.Context(), "job-2", nil, keptChanges{checkpointID: "checkpoint-2"})
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "deliver job-2 outcome", f.queue.MarkOutcomeDelivered(t.Context(), "job-2"))
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 2 || rounds[0].CheckpointID != "checkpoint-1" || rounds[1].CheckpointID != "checkpoint-2" {
		t.Fatalf("rounds = %+v", rounds)
	}
	if task, ok := f.queue.reads.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stopped round = %+v", task)
	}

	claimed = f.claimRound(t, "job-3")
	won, _, err = f.queue.store.FailJob(t.Context(), claimed, "error", nil, keptChanges{}, "")
	if err != nil || !won {
		t.Fatalf("fail without changes: won=%v err=%v", won, err)
	}
	if task, ok := f.queue.reads.Get("job-3"); !ok || task.MergeStatus != api.WorkerMergeStatusAborted {
		t.Fatalf("round without changes = %+v", task)
	}
}

type recoveryRenderer struct{}

func (recoveryRenderer) RenderExecuteFailure(err error) api.WorkerFailure {
	missing, ok := errors.AsType[*workspace.MissingRepositoryError](err)
	if !ok {
		return api.WorkerFailure{Message: ExecuteFailureCode(err)}
	}
	return api.WorkerFailure{Message: missing.Folder}
}

func newDisposalFixture(t *testing.T) *layeredWorkerFixture {
	t.Helper()
	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	return newLayeredWorkerFixture(t, selector)
}

func TestSettlementKeepsUnpublishedWorkAndUnreadableLanes(t *testing.T) {
	for _, end := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusComplete} {
		faults := []string{"none", "save", "round", "both", "missing", "changed"}
		if end != api.WorkerStatusComplete {
			faults = append(faults, "inspection")
		}
		for _, fault := range faults {
			t.Run(string(end)+"/"+fault, func(t *testing.T) {
				ctx := t.Context()
				f := newDisposalFixture(t)
				task := f.claim(t)
				q := f.queue
				q.SetFailureRenderer(recoveryRenderer{})
				saveFails := fault == "save" || fault == "both"
				path := filepath.Join(task.WorkspaceRoot, "main.go")
				want := "package main\n"
				inspectFails := fault == "inspection"
				meta := filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), enginepaths.WorkerRecord.Name())
				if inspectFails {
					testutil.FailErr(t, "disconnect branch record", os.Rename(meta, meta+".offline"))
				}
				if inspectFails || saveFails || fault == "missing" || fault == "changed" {
					want = "package changed\n"
					testutil.FailErr(t, "edit worker file", os.WriteFile(path, []byte(want), 0o644))
				}
				if saveFails {
					store := f.recovery.CheckpointStore().RootDir()
					testutil.FailErr(t, "move checkpoint store", os.Rename(store, store+".offline"))
					testutil.FailErr(t, "block checkpoint storage", os.WriteFile(store, nil, 0o600))
				}
				if fault == "missing" {
					testutil.FailErr(t, "remove private repository", os.RemoveAll(filepath.Join(task.WorkspaceRoot, ".git")))
				}
				if fault == "round" || fault == "both" {
					other := testdbfixture.Open(t, "rounds.db")
					records := workerrecords.New(other)
					q.Branches.SetWorkerLanes(&WorkerLanes{Records: records, Lanes: workerlane.New(f.manager, records)})
					testutil.FailErr(t, "disconnect round reader", other.Close())
				}
				status := end
				stopped := api.WorkerResult{Status: string(api.WorkerStatusCanceled), Summary: task.ID}
				if end == api.WorkerStatusCanceled {
					stopped.ChangeReport = &api.WorkerChangeReport{
						ChangedPaths:   []string{"earlier.go"},
						Changed:        &api.ChangedPathSummary{Files: 1, Sample: []string{"earlier.go"}},
						ReceiptCount:   3,
						WorkspaceDirty: true,
					}
				}
				switch end {
				case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
					t.Fatalf("nonterminal outcome %s", end)
				case api.WorkerStatusFailed:
					if won, err := q.Fail(ctx, task, errors.New("interrupted")); !won || err != nil {
						t.Fatalf("fail: won=%v err=%v", won, err)
					}
				case api.WorkerStatusCanceled:
					testutil.FailErr(t, "cancel worker", q.Cancel(ctx, task.ID, &stopped))
				case api.WorkerStatusComplete:
					if fault == "missing" {
						testdbseed.InsertSession(t, f.db, "child", testdbseed.DefaultProjectID)
						testutil.FailErr(t, "bind child", q.SetChildSessionID(ctx, task.ID, "child"))
						acceptReport(t, q, task.ID, "child")
					}
					won, err := q.Complete(ctx, task, api.WorkerResult{Status: "complete"})
					if saveFails {
						if won || err == nil {
							t.Fatalf("published without a store: won=%v err=%v", won, err)
						}
						won, err = q.Fail(ctx, task, err)
						status = api.WorkerStatusFailed
					}
					if fault == "missing" {
						if _, missing := errors.AsType[*workspace.MissingRepositoryError](err); won || !missing {
							t.Fatalf("completed with missing repository: won=%v err=%v", won, err)
						}
						var returned bool
						won, returned, err = settleFailedClaim(ctx, q, q.reads, task, err, func() error {
							t.Fatal("a missing repository cannot be resurveyed")
							return nil
						})
						if returned {
							t.Fatal("accepted report retried despite missing repository")
						}
						status = api.WorkerStatusFailed
					}
					if !won || err != nil {
						t.Fatalf("settle: won=%v err=%v", won, err)
					}
				}
				if inspectFails {
					testutil.FailErr(t, "restore branch record", os.Rename(meta+".offline", meta))
				}
				got, ok, err := q.store.readTask(ctx, task.ID)
				if err != nil || !ok || got.Status != status || (got.MergeStatus == api.WorkerMergeStatusPending) != (fault == "changed") {
					t.Fatalf("settled job = %+v, err=%v", got, err)
				}
				if fault == "changed" {
					verifyPublishedChanges(t, f.recovery, got, &stopped)
				}
				if inspectFails || saveFails || fault == "missing" {
					verify := func(result *api.WorkerResult) {
						checkUnpublishedResult(t, result, fault, task.WorkspaceRoot, inspectFails, saveFails)
					}
					verify(got.Result)
					if end == api.WorkerStatusCanceled {
						verify(&stopped)
					}
					f.verifyRetainedAfterRestart(t, got, end, fault, verify)
				}
				if end == api.WorkerStatusCanceled {
					if fault == "none" {
						report := stopped.ChangeReport
						if report == nil || report.WorkspaceDirty || len(report.ChangedPaths) != 0 || report.Changed != nil || report.ReceiptCount != 3 {
							t.Fatalf("unchanged round = %+v", report)
						}
					}
					wantSummary := task.ID
					if saveFails || inspectFails {
						wantSummary += "\n\nworker_workspace_unavailable"
					} else if fault == "missing" {
						wantSummary += "\n\n" + task.WorkspaceRoot
					}
					if got.Result == nil || got.Result.Summary != wantSummary || stopped.Summary != wantSummary {
						t.Fatalf("stop result = %+v, stored = %+v", stopped, got.Result)
					}
				}
				data, err := os.ReadFile(path)
				if fault == "none" {
					if got.WorkspaceRoot != "" || !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("unmodified branch survived: root=%q err=%v", got.WorkspaceRoot, err)
					}
				} else if err != nil || got.WorkspaceRoot != task.WorkspaceRoot || string(data) != want {
					t.Fatalf("lost branch: root=%q data=%q err=%v", got.WorkspaceRoot, data, err)
				}
				if fault != "none" {
					f.reconcileAttachedProject(t)
					assertFileHolds(t, path, want)
				}
				if fault == "changed" && end == api.WorkerStatusCanceled {
					landed, err := newMergeServiceForFixture(t, f).PromoteOverlay(ctx, "", got.ID, api.PromoteOverlayInput{})
					testutil.FailErr(t, "land stopped edit", err)
					if landed.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("stopped change = %+v", landed)
					}
					assertFileHolds(t, filepath.Join(f.source, "main.go"), want)
				}
			})
		}
	}
}

func TestCancellationWithoutSpaceForInspectionDiscardsEarlierPaths(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	testutil.FailErr(t, "edit worker file", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
	if !f.recovery.ReleaseSpaceReserve() {
		t.Fatal("could not release the cancellation reserve")
	}
	result := api.WorkerResult{Status: "canceled", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"earlier.go"}, ReceiptCount: 2}}
	testutil.FailErr(t, "cancel without optional inspection", f.queue.Cancel(t.Context(), task.ID, &result))
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.Result == nil || got.MergeStatus == api.WorkerMergeStatusPending {
		t.Fatalf("uninspected cancellation = %+v", got)
	}
	for _, report := range []*api.WorkerChangeReport{result.ChangeReport, got.Result.ChangeReport} {
		// The recovery record names main.go. Nothing says that it is all that changed.
		if !workercompletion.ChangesUnread(report) || !slices.Equal(report.ChangedPaths, []string{"main.go"}) || report.ReceiptCount != 2 {
			t.Fatalf("uninspected changes = %+v", report)
		}
	}
}

func verifyPublishedChanges(t *testing.T, recovery *recovery.Coordinator, got *api.WorkerTask, stopped *api.WorkerResult) {
	t.Helper()
	verifySavedRound(t, got.Result)
	if got.Status == api.WorkerStatusCanceled {
		verifySavedRound(t, stopped)
		if stopped.ChangeReport.ReceiptCount != 3 || got.Result.ChangeReport.ReceiptCount != 3 {
			t.Fatal("lost the canceled worker's receipts")
		}
	}
	storeDir, id, ok := workspace.BranchCheckpoint(got.WorkspaceRoot)
	if !ok || storeDir == "" || id == "" {
		t.Fatalf("pending job has no checkpoint: %+v", got)
	}
	manifest, err := recovery.CheckpointStore().LoadManifest(id)
	testutil.FailErr(t, "open committed checkpoint", err)
	if len(manifest.Entries) == 0 {
		t.Fatal("checkpoint omits the worker edit")
	}
}

func verifySavedRound(t *testing.T, result *api.WorkerResult) {
	t.Helper()
	if result == nil || result.ChangeReport == nil {
		t.Fatalf("saved round lost its change report: %+v", result)
	}
	report := result.ChangeReport
	if report.WorkspaceDirty || !slices.Equal(report.ChangedPaths, []string{"main.go"}) ||
		report.Changed == nil || !slices.Equal(report.Changed.Sample, report.ChangedPaths) {
		t.Fatalf("saved round change report = %+v", report)
	}
}

func (f *layeredWorkerFixture) verifyRetainedAfterRestart(t *testing.T, got *api.WorkerTask, end api.WorkerStatus, fault string, verify func(*api.WorkerResult)) {
	t.Helper()
	dbPath := filepath.Join(f.db.DataDir(), "store.db")
	testutil.FailErr(t, "stop before reading retained work", f.db.Close())
	f.db = testdbfixture.OpenPath(t, dbPath)
	restarted := NewSQLServices(f.db, 4)
	again, found, err := restarted.Queue.reads.ReadTask(t.Context(), got.ID)
	if err != nil || !found || again.Status != got.Status {
		t.Fatalf("read retained work after restart = %+v, %v", again, err)
	}
	verify(again.Result)
	notice := "worker_workspace_unavailable"
	if fault == "missing" {
		notice = got.WorkspaceRoot
	}
	if !strings.Contains(again.Result.Summary, notice) || !strings.Contains(again.Error, notice) || again.Error != got.Error {
		t.Fatalf("recovery after restart: result=%+v error=%q before=%q", again.Result, again.Error, got.Error)
	}
	if got.Status == api.WorkerStatusFailed && (again.Failure == nil || !strings.Contains(again.Failure.Message, notice)) {
		t.Fatalf("failure card after restart = %+v", again.Failure)
	}
	if end == api.WorkerStatusFailed && !strings.HasPrefix(again.Error, "interrupted\n\n") {
		t.Fatalf("lost original failure: %q", again.Error)
	}
}

func checkUnpublishedResult(t *testing.T, result *api.WorkerResult, fault, root string, inspectFails, saveFails bool) {
	t.Helper()
	if result == nil || result.ChangeReport == nil || !result.ChangeReport.WorkspaceDirty {
		t.Fatalf("unpublished change report = %+v", result)
	}
	if inspectFails && (len(result.ChangeReport.ChangedPaths) != 0 || result.ChangeReport.Changed != nil) {
		t.Fatalf("unverified round reported paths: %+v", result.ChangeReport)
	}
	if saveFails {
		if !slices.Contains(result.ChangeReport.ChangedPaths, "main.go") || !strings.Contains(result.Summary, "worker_workspace_unavailable") {
			t.Fatalf("unpublished file = %+v, summary = %q", result.ChangeReport, result.Summary)
		}
	} else if fault == "missing" && !strings.Contains(result.Summary, root) {
		t.Fatalf("missing repository recovery folder = %q", result.Summary)
	}
}

func TestSettledChangesReachTheParentAfterTheFolderChanges(t *testing.T) {
	for _, tc := range []struct {
		end    api.WorkerStatus
		fault  string
		checks string
	}{
		{api.WorkerStatusComplete, "", "unchanged without check"},
		{api.WorkerStatusComplete, "", "unchanged with check"},
		{api.WorkerStatusComplete, "", "none"},
		{api.WorkerStatusComplete, "", "invocation"},
		{api.WorkerStatusComplete, "", "ledger"},
		{api.WorkerStatusComplete, "", "ledger without transcript"},
		{api.WorkerStatusComplete, "", "conflicting job"},
		{api.WorkerStatusComplete, "", "delayed terminal"},
		{api.WorkerStatusComplete, "", "inexact before settlement"},
		{api.WorkerStatusComplete, "", "inexact after settlement"},
		{api.WorkerStatusComplete, "", "retry after inexact"},
		{api.WorkerStatusComplete, "", "other job"},
		{api.WorkerStatusComplete, "", "late"},
		{api.WorkerStatusComplete, "", "duplicate"},
		{api.WorkerStatusComplete, "", "unreadable"},
		{api.WorkerStatusFailed, "", "invocation"},
		{api.WorkerStatusCanceled, "", "invocation"},
		{api.WorkerStatusFailed, "save", "invocation"},
		{api.WorkerStatusCanceled, "save", "invocation"},
		{api.WorkerStatusFailed, "inspection", "invocation"},
	} {
		t.Run(string(tc.end)+"/"+tc.checks+"/"+tc.fault, func(t *testing.T) {
			runSettledChangesAfterFolderChangesCase(t, tc.end, tc.fault, tc.checks)
		})
	}
}

func runSettledChangesAfterFolderChangesCase(t *testing.T, end api.WorkerStatus, fault, checks string) {
	t.Helper()
	ctx := t.Context()
	f := newDisposalFixture(t)
	repos := store.NewSQL(f.db)
	host := session.NewHost(repos, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	host.Workers.Summaries.SetTasks(f.queue.reads)
	host.Workers.Results.SetWorkers(f.queue.reads)
	host.Verification.SetDataDir(t.TempDir())
	host.Verification.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	surveys := 0
	host.Verification.SetRevisionSource(func(context.Context, string) (string, string) {
		surveys++
		if fault != "" {
			return "incomplete", ""
		}
		return "settled", "root"
	})
	f.queue.Branches.SetSettledChecks(host.Verification.SettledWorkerChecks)
	task := f.claimForDelivery(t, repos)
	child, err := repos.Sessions.Get(ctx, task.ChildSessionID)
	testutil.FailErr(t, "load child", err)
	record := func(job string) {
		host.Verification.RecordSourceRunEvidence(workercontext.WithJob(ctx, job), child.ID, child, verification.ProducerVerify, tools.SourceRunCapture{
			CheckID: "check", Command: "check", IsCheck: true, Cwd: ".", Verdict: api.SourceVerdictPassed,
			SourceRevision: "settled", SourceRootDigest: "root",
		})
	}
	inexact := func() {
		host.Verification.RecordSourceRunEvidence(workercontext.WithJob(ctx, task.ID), child.ID, child, verification.ProducerVerify, tools.SourceRunCapture{
			CheckID: "mixed", Command: "check", IsCheck: true, Cwd: ".", Verdict: api.SourceVerdictUnverifiable,
		})
	}
	invoke := func(id string) {
		testutil.FailErr(t, "record invocation", repos.Transcript.AppendMessages(ctx, child.ID, api.Message{
			ID: id, WorkerID: task.ID, Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{ToolCallID: id, Invocation: &api.InvocationReceipt{
				ID: id, ToolCallID: id, Tool: "verify", Status: api.InvocationStatusCompleted,
				SourceRevision: "settled", SourceRootDigest: "root", SourceVerdict: api.SourceVerdictPassed,
			}},
		}))
	}
	wantIDs := []string{"first"}
	switch checks {
	case "unchanged with check", "unchanged without check":
		checked := checks == "unchanged with check"
		wantSurveys := 0
		if checked {
			record(task.ID)
			wantSurveys = 1
		}
		f.settleForDelivery(t, task, end)
		f.checkUnchangedRound(t, host, task.ID, checked, wantSurveys)
		if surveys != wantSurveys {
			t.Fatalf("surveys after delivery = %d, want %d", surveys, wantSurveys)
		}
		return
	case "none", "other job":
		wantIDs = nil
		if checks == "other job" {
			record("previous")
		}
	case "inexact before settlement":
		record(task.ID)
		inexact()
		wantIDs = []string{"source-run:check", "source-run:mixed"}
	case "retry after inexact":
		inexact()
		record(task.ID)
		wantIDs = []string{"source-run:mixed", "source-run:check"}
	case "ledger without transcript", "inexact after settlement":
		record(task.ID)
		wantIDs = []string{"source-run:check"}
	case "conflicting job":
		invoke("check")
		record("previous")
		wantIDs = nil
	case "ledger", "duplicate":
		testutil.FailErr(t, "record launch", repos.Transcript.AppendMessages(ctx, child.ID, api.Message{
			ID: "launch", WorkerID: task.ID, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "check", Name: "verify"}},
		}))
		record("")
		wantIDs = []string{"source-run:check"}
	case "unreadable":
		invoke("first")
		testutil.FailErr(t, "block evidence", os.WriteFile(filepath.Join(host.Verification.EvidenceRootFor(child), inspector.DefaultEvidenceDir), nil, 0o600))
		wantIDs = nil
	default:
		invoke("first")
	}
	var checkErr error
	f.queue.SetRoundDeliveryHooks(func(_ context.Context, _ *api.WorkerTask, _ bool, _ string, changes RoundChanges, _ *api.WorkerChangeReport) string {
		checkErr = changes.CheckErr
		return ""
	}, nil)
	got := f.settleEditedRound(t, task, end, fault)
	if (checkErr != nil) != (checks == "unreadable") {
		t.Fatalf("check history error at delivery = %v", checkErr)
	}
	report := got.Result.ChangeReport
	revision, digest := "", ""
	wantSurveys := 0
	if len(wantIDs) != 0 && end != api.WorkerStatusCanceled && fault != "inspection" {
		wantSurveys = 1
	}
	if fault == "" && wantSurveys == 1 {
		revision, digest = "settled", "root"
	} else {
		wantIDs = nil
	}
	if surveys != wantSurveys || !slices.Equal(report.SettledCheckIds, wantIDs) {
		t.Errorf("surveys=%d receipts=%v, want %d and %v", surveys, report.SettledCheckIds, wantSurveys, wantIDs)
	}
	switch checks {
	case "late":
		invoke("delayed")
	case "inexact after settlement":
		inexact()
	case "duplicate", "delayed terminal":
		record(task.ID)
	}
	if report.SourceRevision != revision || report.SourceRootDigest != digest {
		t.Errorf("settled identity: %+v", report)
	}
	if report.WorkspaceDirty != (fault != "") || len(report.DiffStat) != 0 {
		t.Errorf("saved state or stale diff: %+v", report)
	}
	if fault == "inspection" {
		if report.Changed != nil || len(report.ChangedPaths) != 0 {
			t.Errorf("unreadable inspection supplied evidence: %+v", report)
		}
	} else {
		checkObservedTotals(t, report.Changed)
	}
	testutil.FailErr(t, "later edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "later.go"), []byte("package later\n"), 0o600))
	checkParentDelivery(t, host, repos, got, end, checks)
}

func (f *layeredWorkerFixture) checkUnchangedRound(t *testing.T, host *session.Host, id string, checked bool, wantSurveys int) {
	t.Helper()
	ctx := t.Context()
	got, ok := f.queue.reads.Get(id)
	if !ok || got.Result == nil || got.Result.ChangeReport == nil {
		t.Fatalf("missing settlement: %+v", got)
	}
	report := got.Result.ChangeReport
	if report.WorkspaceDirty || report.Changed != nil || len(report.ChangedPaths) != 0 || len(report.DiffStat) != 0 {
		t.Fatalf("unchanged result retained edits: %+v", report)
	}
	deps := plantest.Deps(workerrecords.New(f.db))
	deps.Checks = host.Verification
	out, err := plantest.New(t, deps).EvaluateCriteria(ctx, workerplan.DeliveryInput{
		Worker: workerrecords.Worker{Criteria: []string{"test:pass:check"}},
		Job:    got, JobComplete: true, ChangeReport: report,
	})
	testutil.FailErr(t, "evaluate unchanged delivery", err)
	if len(out) != 1 || out[0].Passed != checked || len(report.SettledCheckIds) != wantSurveys {
		t.Fatalf("checks: %+v, report=%+v", out, report)
	}
}

func (f *layeredWorkerFixture) settleEditedRound(t *testing.T, task *api.WorkerTask, end api.WorkerStatus, fault string) *api.WorkerTask {
	t.Helper()
	root := task.WorkspaceRoot
	testutil.FailErr(t, "delete scoped file", os.Remove(filepath.Join(root, "main.go")))
	testutil.FailErr(t, "rename file", os.Rename(filepath.Join(root, "gone.go"), filepath.Join(root, "after.go")))
	testutil.FailErr(t, "make folder", os.Mkdir(filepath.Join(root, "empty"), 0o755))
	testutil.FailErr(t, "add symlink", os.Symlink("after.go", filepath.Join(root, "link")))
	verifyInspectedKinds(t, task, "")
	meta := filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerRecord.Name())
	switch fault {
	case "inspection":
		testutil.FailErr(t, "hide branch record", os.Rename(meta, meta+".offline"))
	case "save":
		dir := f.recovery.CheckpointStore().RootDir()
		testutil.FailErr(t, "disconnect checkpoint store", os.Rename(dir, dir+".offline"))
		testutil.FailErr(t, "block checkpoint store", os.WriteFile(dir, nil, 0o600))
	}
	f.settleForDelivery(t, task, end)
	if fault == "inspection" {
		testutil.FailErr(t, "restore branch record", os.Rename(meta+".offline", meta))
	}
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Result == nil || got.Result.ChangeReport == nil {
		t.Fatalf("missing settlement: %+v", got)
	}
	if fault == "" {
		_, id, ok := workspace.BranchCheckpoint(root)
		if !ok || id == "" {
			t.Fatal("worker did not publish its changes")
		}
		verifyInspectedKinds(t, got, id)
	}
	return got
}

func checkParentDelivery(t *testing.T, host *session.Host, repos *store.Repositories, got *api.WorkerTask, end api.WorkerStatus, checks string) {
	t.Helper()
	ctx := t.Context()
	report := got.Result.ChangeReport
	host.Verification.SetRevisionSource(func(context.Context, string) (string, string) {
		t.Error("delivery requested the revision of a later round")
		return "later", "other"
	})
	input, ok, err := host.Workers.Results.TaskByID(ctx, got.ID)
	testutil.FailErr(t, "read delivery input", err)
	if !ok {
		t.Fatal("missing delivery input")
	}
	if end == api.WorkerStatusFailed {
		err := host.Workers.Results.ProjectFailure(ctx, input, errors.New(got.Error))
		testutil.FailErr(t, "project failed worker", err)
	} else {
		_, err := host.Workers.Results.ProjectResult(ctx, input, *got.Result)
		testutil.FailErr(t, "project worker", err)
	}
	msgs, err := repos.Transcript.GetMessages(ctx, got.ParentSessionID)
	testutil.FailErr(t, "read parent", err)
	for _, msg := range msgs {
		if msg.WorkerSummary == nil || msg.WorkerSummary.WorkerID != got.ID {
			continue
		}
		env, parsed := workercompletion.ParseWorkerCompletionEnvelope(msg.WorkerSummary.Envelope)
		if !parsed || env.Proof.WorkspaceDirty != report.WorkspaceDirty || !reflect.DeepEqual(env.Proof.Changed, report.Changed) {
			t.Fatalf("parent proof %+v, committed %+v", env.Proof, report)
		}
		if end == api.WorkerStatusComplete {
			want := workercompletion.EvidenceStatusUnmet
			switch checks {
			case "invocation", "ledger", "ledger without transcript", "retry after inexact":
				want = workercompletion.EvidenceStatusSatisfied
			}
			// The assistant-report parser discards host-only obligations.
			doc, ok := workercompletionxml.Unmarshal(msg.WorkerSummary.Envelope)
			if !ok {
				t.Fatal("invalid delivered envelope")
			}
			var delivered workercompletion.WorkerCompletionReport
			testutil.FailErr(t, "decode delivered report", json.Unmarshal([]byte(doc.ReportJSON), &delivered))
			obligations := delivered.EvidenceObligations
			if len(obligations) != 1 || obligations[0].Status != want {
				t.Fatalf("parent validation = %+v, want %s", obligations, want)
			}
		}
		return
	}
	t.Fatal("no parent envelope")
}

func (f *layeredWorkerFixture) claimForDelivery(t *testing.T, repos *store.Repositories) *api.WorkerTask {
	t.Helper()
	ctx := t.Context()
	parent, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := repos.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	id, err := f.queue.Enqueue(ctx, api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source, WorkspaceRootID: "root-id",
		ParentSessionID: parent.ID, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		AgentType: "implementer", Prompt: "Update main.go", Brief: "Update main.go",
	})
	testutil.FailErr(t, "enqueue", err)
	claim, err := f.queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	testutil.FailErr(t, "bind child", f.queue.SetChildSessionID(ctx, id, child.ID))
	task, err := f.queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = claim.ClaimToken
	return task
}

func (f *layeredWorkerFixture) settleForDelivery(t *testing.T, task *api.WorkerTask, end api.WorkerStatus) {
	t.Helper()
	ctx := t.Context()
	f.queue.SetFailureRenderer(recoveryRenderer{})
	paths := []string{"after.go", "empty", "gone.go", "link", "main.go"}
	earlier := &api.WorkerChangeReport{ChangedPaths: paths, Changed: &api.ChangedPathSummary{Files: len(paths)}, DiffStat: []api.WorkerDiffStat{{Path: "main.go", Insertions: 3}}}
	var won bool
	var err error
	switch end {
	case api.WorkerStatusComplete:
		won, err = f.queue.Complete(ctx, task, api.WorkerResult{Status: "complete", Summary: "Updated sources", ReportEvaluated: true, ChangeReport: earlier})
	case api.WorkerStatusCanceled:
		result := api.WorkerResult{Status: "canceled", ChangeReport: earlier}
		testutil.FailErr(t, "cancel", f.queue.Cancel(ctx, task.ID, &result))
		checkObservedTotals(t, result.ChangeReport.Changed)
		return
	case api.WorkerStatusFailed:
		won, err = f.queue.Fail(ctx, task, errors.New("interrupted"))
	default:
		t.Fatalf("unexpected ending: %s", end)
	}
	if err != nil || !won {
		t.Fatalf("settlement: won=%v err=%v", won, err)
	}
}

func checkObservedTotals(t *testing.T, changed *api.ChangedPathSummary) {
	t.Helper()
	if changed == nil || changed.Files != 4 || changed.Deleted != 2 || changed.Directories != 1 || len(changed.Sample) != 5 || changed.Sample[0] != "main.go" {
		t.Errorf("settled summary: %+v", changed)
	}
}

func verifyInspectedKinds(t *testing.T, task *api.WorkerTask, id string) {
	t.Helper()
	entries, err := session.InspectOverlayChangedEntries(t.Context(), task, nil, id)
	testutil.FailErr(t, "inspect changes", err)
	want := map[string]workercompletion.ChangedEntryKind{
		"after.go": workercompletion.ChangedEntryKindFile,
		"empty":    workercompletion.ChangedEntryKindDirectory,
		"gone.go":  workercompletion.ChangedEntryKindFile,
		"link":     workercompletion.ChangedEntryKindSymlink,
		"main.go":  workercompletion.ChangedEntryKindFile,
	}
	if len(entries) != len(want) {
		t.Errorf("inspected entries: %+v", entries)
	}
	for _, entry := range entries {
		if want[entry.Path] != entry.Kind || entry.Deleted != (entry.Path == "main.go" || entry.Path == "gone.go") {
			t.Errorf("inspected entry: %+v", entry)
		}
	}
}
