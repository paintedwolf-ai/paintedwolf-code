package worker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerlane"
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

	testutil.FailErr(t, "insert running round", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-4", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "survey", Brief: "survey",
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-4"}, f.workerID, workerrecords.RoundSpec{JobID: "job-4", ExecutionTarget: "local"})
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
	won, err := f.queue.store.FailJob(t.Context(), claimed, "limit", nil, keptChanges{checkpointID: "checkpoint-1"}, "")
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

	f.claimRound(t, "job-2")
	won, err = f.queue.store.CancelJob(t.Context(), "job-2", nil, keptChanges{checkpointID: "checkpoint-2"})
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 2 || rounds[0].CheckpointID != "checkpoint-1" || rounds[1].CheckpointID != "checkpoint-2" {
		t.Fatalf("rounds = %+v", rounds)
	}
	if task, ok := f.queue.reads.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stopped round = %+v", task)
	}

	claimed = f.claimRound(t, "job-3")
	won, err = f.queue.store.FailJob(t.Context(), claimed, "error", nil, keptChanges{}, "")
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

func TestSettlementKeepsUnpublishedWorkAndUnreadableLanes(t *testing.T) {
	for _, end := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusComplete} {
		faults := []string{"none", "save", "round", "both", "missing", "changed"}
		if end != api.WorkerStatusComplete {
			faults = append(faults, "inspection")
		}
		for _, fault := range faults {
			t.Run(string(end)+"/"+fault, func(t *testing.T) {
				ctx := t.Context()
				selector := platform.NewSelector(platform.Config{})
				selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
					return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
				}
				selector.Confinement = nil
				f := newLayeredWorkerFixture(t, selector)
				recovery := openFixtureRecovery(t, f.branches)
				f.manager.WithRecovery(recovery)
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
					store := recovery.CheckpointStore().RootDir()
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
						won, returned, err = settleFailedClaim(ctx, q, q.reads, task, err)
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
					verifyPublishedChanges(t, recovery, got, &stopped)
				}
				if inspectFails || saveFails || fault == "missing" {
					verify := func(result *api.WorkerResult) {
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
						} else if fault == "missing" && !strings.Contains(result.Summary, task.WorkspaceRoot) {
							t.Fatalf("missing repository recovery folder = %q", result.Summary)
						}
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
	recovery := openFixtureRecovery(t, f.branches)
	f.manager.WithRecovery(recovery)
	task := f.claim(t)
	testutil.FailErr(t, "edit worker file", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
	if !recovery.ReleaseSpaceReserve() {
		t.Fatal("could not release the cancellation reserve")
	}
	result := api.WorkerResult{Status: "canceled", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"earlier.go"}, ReceiptCount: 2}}
	testutil.FailErr(t, "cancel without optional inspection", f.queue.Cancel(t.Context(), task.ID, &result))
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.Result == nil || got.MergeStatus == api.WorkerMergeStatusPending {
		t.Fatalf("uninspected cancellation = %+v", got)
	}
	for _, report := range []*api.WorkerChangeReport{result.ChangeReport, got.Result.ChangeReport} {
		if report == nil || !report.WorkspaceDirty || len(report.ChangedPaths) != 0 || report.Changed != nil || report.ReceiptCount != 2 {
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
