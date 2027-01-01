package worker

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPendingPeersMatchTheResultsOnTheBoard(t *testing.T) {
	ctx := t.Context()
	for _, variant := range []string{"shelve", "round", "carried", "shelved latest only", "unchanged", "close", "reject", "land", "applying", "rebasing", "three workers"} {
		t.Run(variant, func(t *testing.T) {
			files := func(body string) map[string][]byte { return map[string][]byte{"file.txt": []byte(body + "\n")} }
			h := overlayNewDispositionHarness(t, files("base"))
			q := h.svcs.Queue
			h.merge.Sessions = h.svcs.Tasks
			paths := []string{"file.txt", "note.txt"}
			_, _, a := h.createWorkerAndRound(t, "author", "implementer", "write", "a", paths, files("a"))
			editor, _, b := h.createWorkerAndRound(t, "editor", "implementer", "write", "b", paths, files("b"))
			roster := workerroster.Source{Reader: h.ops.Reader}
			check := func(job string, want ...string) {
				t.Helper()
				tasks, err := h.svcs.Tasks.ListBySession(ctx, "", h.parent)
				testutil.FailErr(t, "read tasks", err)
				plan, err := roster.MergePlan(ctx, h.parent, tasks)
				testutil.FailErr(t, "plan", err)
				result, err := h.merge.PreviewForSession(ctx, h.parent, job, "summary", nil)
				testutil.FailErr(t, "preview", err)
				shared := len(want) > 0
				if shared && len(plan.SharedPaths) == 1 {
					names := slices.Clone(plan.SharedPaths[0].OverlayIDs)
					if plan.SharedPaths[0].Path != "file.txt" || len(names) != plan.PendingCount || !slices.Contains(names, a) {
						t.Fatalf("wrong shared row: %+v", plan)
					}
					for _, handle := range want {
						if !slices.Contains(names, handle) {
							t.Fatalf("preview peer %s missing on board %+v", handle, plan)
						}
					}
					if len(result.PathStatus) != 1 || result.PathStatus[0].Path != "file.txt" || !slices.Equal(result.PathStatus[0].OverlapOverlayIDs, want) {
						t.Fatalf("preview paths: %+v", result.PathStatus)
					}
				}
				if plan.PendingCount != 1+len(want) || shared != (len(plan.SharedPaths) == 1) || result.UnknownOverlap != nil || !slices.Equal(result.OverlapOverlayIDs, want) {
					t.Errorf("job %q plan %+v overlaps %v unknown %+v want %v", job, plan, result.OverlapOverlayIDs, result.UnknownOverlap, want)
				}
			}
			check("a", b)
			switch variant {
			case "close":
				_, err := h.records.Close(ctx, h.coord, workerrecords.Op{ID: "close"}, editor, "finished")
				testutil.FailErr(t, "close", err)
				check("a", b)
				return
			case "reject", "land":
				relation := recordrelations.Landings
				args := map[string]any{"overlay_id": b}
				if variant == "reject" {
					relation = recordrelations.Rejections
					args["reason"] = "not needed"
				}
				_, err := h.decide(t, relation, "decide", args)
				testutil.FailErr(t, string(relation), err)
				check("a")
				return
			case "applying":
				_, won, err := q.store.BeginMergeApply(ctx, "b")
				testutil.FailErr(t, "claim landing", err)
				if !won {
					t.Fatal("did not acquire landing")
				}
				check("a", b)
				return
			case "rebasing":
				testutil.FailErr(t, "rebase", q.store.SetMergeStatuses(ctx, []MergeStatusUpdate{{JobID: "b", Status: api.WorkerMergeStatusRebasing}}))
				check("a", b)
				check("b", a)
				return
			case "three workers":
				_, _, c := h.createWorkerAndRound(t, "reviewer", "implementer", "write", "c", paths, files("c"))
				want := []string{b, c}
				slices.Sort(want)
				check("a", want...)
				return
			case "shelve":
				_, err := h.decide(t, recordrelations.Shelvings, "shelve", map[string]any{"overlay_id": b, "reason": "later"})
				testutil.FailErr(t, "shelve", err)
				check("a")
				return
			}
			_, err := h.runTool(t, InstructWorkerTool, "continue", map[string]any{"worker": "editor", "instructions": "revise the edit", "agent_type": "implementer"})
			testutil.FailErr(t, "instruct", err)
			testutil.FailErr(t, "deliver prior round", q.MarkOutcomeDelivered(ctx, "b"))
			claimed, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "overlay-poller", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim", err)
			if claimed == nil {
				t.Fatal("continuation did not run")
			}
			if variant == "unchanged" {
				comp, err := q.store.CompleteJob(ctx, deliveryPending, claimed.ID, api.WorkerResult{Status: "complete", Summary: "unchanged"}, claimed.ClaimToken, "", "", "", "")
				testutil.FailErr(t, "complete unchanged", err)
				if !comp.Committed {
					t.Fatal("continuation did not commit")
				}
				check("a", b)
				return
			}
			prior, ok := h.svcs.Tasks.Get("b")
			if !ok {
				t.Fatal("missing prior")
			}
			nextFiles := files("b2")
			if variant == "carried" {
				// A separate checkpoint reports just the new round's edits.
				prior.WorkspaceRoot = filepath.Join(h.dataDir, "worker-branches", claimed.ID)
				overlayCopyDirFiles(t, h.primary, prior.WorkspaceRoot)
				prior.WorkspaceBaselinePath = testbaseline.Durable(t, "root", h.sqlDB, claimed.ID, h.primary)
				testbaseline.RecordBranch(t, "root", h.primary, prior.WorkspaceRoot)
				nextFiles = map[string][]byte{"note.txt": []byte("note")}
			}
			bound, err := q.store.SetWorkerWorkspace(ctx, claimed.ID, prior.WorkspaceRoot, prior.WorkspaceBaselinePath)
			testutil.FailErr(t, "continue lane", err)
			if !bound {
				t.Fatal("lane not bound")
			}
			claimed = readBoundWorker(t, h.svcs.Tasks, claimed.ID)
			overlayWriteFiles(t, claimed.WorkspaceRoot, nextFiles)
			report := BuildChangeReport(ctx, *claimed, ChangeReportDeps{})
			testutil.FailErr(t, "publish result", h.checkpoints.PublishComposedManifest(ctx, checkpoint.Manifest{
				CheckpointID: "chk-b2", FormatVersion: checkpoint.FormatVersion, WorkerID: claimed.ID, TaskID: claimed.ID, ProjectID: testdbseed.DefaultProjectID,
			}, nil))
			comp, err := q.store.CompleteJob(ctx, deliveryPending, claimed.ID, api.WorkerResult{Status: "complete", Summary: "revised", ChangeReport: &report}, claimed.ClaimToken, api.WorkerMergeStatusPending, "", "chk-b2", "")
			testutil.FailErr(t, "complete", err)
			if !comp.Committed {
				t.Fatal("not committed")
			}
			b2 := overlaySingleResultID(t, h.sqlDB, claimed.ID)
			check("a", b2)
			if variant == "carried" {
				tasks, err := h.svcs.Tasks.ListBySession(ctx, "", h.parent)
				testutil.FailErr(t, "read jobs", err)
				plan, err := roster.MergePlan(ctx, h.parent, tasks)
				testutil.FailErr(t, "plan for carried result", err)
				for _, entry := range plan.Entries {
					if entry.OverlayID == b2 {
						h.checkCarriedPaths(t, entry)
						return
					}
				}
				t.Fatal("missing latest result")
				return
			}
			check(claimed.ID, a)
			check("b", a)
			_, err = h.decide(t, recordrelations.ResultChanges, "older", map[string]any{"overlay_id": b})
			testutil.FailErr(t, "preview older result", err)
			if variant == "shelved latest only" {
				_, err = h.records.SetChange(ctx, h.coord, workerrecords.Op{ID: "shelve-only"}, b2, workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
				testutil.FailErr(t, "record latest disposition", err)
				check("a", b)
				return
			}
			_, err = h.decide(t, recordrelations.Shelvings, "shelve-new", map[string]any{"overlay_id": b2, "reason": "later"})
			testutil.FailErr(t, "shelve latest", err)
			check("a")
		})
	}
}

// The short entry has no single-round summary. Its worker name leads
// to the round handles and each handle leads to the files it changed.
func (h *overlayDispositionHarness) checkCarriedPaths(t *testing.T, entry api.OverlayMergePlanEntry) {
	t.Helper()
	raw, err := h.runTool(t, WorkerHistoryTool, "history", map[string]any{"worker": entry.Worker})
	testutil.FailErr(t, "history", err)
	var history struct {
		Rounds []struct {
			Handle string `json:"overlay_id"`
		} `json:"rounds"`
	}
	testutil.FailErr(t, "decode history", json.Unmarshal([]byte(raw), &history))
	if len(history.Rounds) != 2 || (history.Rounds[0].Handle != entry.OverlayID && history.Rounds[1].Handle != entry.OverlayID) {
		t.Fatalf("wrong worker history: %+v", history)
	}
	var paths []string
	for _, round := range history.Rounds {
		raw, err = h.decide(t, recordrelations.ResultChanges, "preview-"+round.Handle, map[string]any{"overlay_id": round.Handle})
		testutil.FailErr(t, "preview history result", err)
		var preview tooloutput.OverlayToolResult
		testutil.FailErr(t, "decode preview", json.Unmarshal([]byte(raw), &preview))
		if preview.ResultHandle != round.Handle || preview.Changed == nil || preview.Changed.Omitted != 0 {
			t.Fatalf("wrong preview %+v", preview)
		}
		paths = append(paths, preview.Changed.Sample...)
	}
	slices.Sort(paths)
	if !slices.Equal(paths, entry.ChangedPaths) {
		t.Fatalf("worker history exposed %v but selection carried %v", paths, entry.ChangedPaths)
	}
}

// A peer whose job is damaged is named as unknown until its own records settle
// what became of its changes.
func TestADamagedPeerIsNamedUntilItIsDecided(t *testing.T) {
	for _, decided := range []bool{false, true} {
		t.Run(fmt.Sprintf("decided=%t", decided), func(t *testing.T) {
			ctx := t.Context()
			files := func(body string) map[string][]byte { return map[string][]byte{"file.txt": []byte(body + "\n")} }
			h := overlayNewDispositionHarness(t, files("base"))
			h.merge.Sessions = h.svcs.Tasks
			paths := []string{"file.txt"}
			h.createWorkerAndRound(t, "author", "implementer", "write", "a", paths, files("a"))
			_, _, b := h.createWorkerAndRound(t, "editor", "implementer", "write", "b", paths, files("b"))
			_, _, c := h.createWorkerAndRound(t, "reviewer", "implementer", "write", "c", paths, files("c"))
			var unknown []string
			if decided {
				_, err := h.decide(t, recordrelations.Rejections, "decide", map[string]any{"overlay_id": b, "reason": "not needed"})
				testutil.FailErr(t, "reject", err)
			} else {
				unknown = []string{"editor"}
			}
			_, err := h.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET created_at = 'unreadable', result_json = '[]' WHERE id = 'b'`)
			testutil.FailErr(t, "damage the editor's job", err)

			out, err := h.merge.PreviewForSession(ctx, h.parent, "a", "summary", nil)
			testutil.FailErr(t, "preview beside a damaged peer", err)
			var named []string
			if gap := out.UnknownOverlap; gap != nil {
				if gap.ListUnread {
					t.Error("one damaged peer made the whole list unread")
				}
				named = gap.Workers
			}
			if !slices.Equal(named, unknown) || !slices.Equal(out.OverlapOverlayIDs, []string{c}) {
				t.Errorf("overlaps %v, unknown %v, want %s and unknown %v", out.OverlapOverlayIDs, named, c, unknown)
			}
			roster := workerroster.Source{Reader: h.ops.Reader}
			tasks, err := h.svcs.Tasks.ListBySession(ctx, "", h.parent)
			testutil.FailErr(t, "read tasks", err)
			plan, err := roster.MergePlan(ctx, h.parent, tasks)
			testutil.FailErr(t, "plan beside a damaged peer", err)
			if plan.PendingCount != 2 || len(plan.SharedPaths) != 1 || !slices.Equal(plan.UnreadableWorkers, unknown) {
				t.Errorf("plan = %+v, want two results and unreadable %v", plan, unknown)
			}
			board, err := roster.Board(ctx, h.parent)
			testutil.FailErr(t, "board beside a damaged peer", err)
			for _, w := range board {
				if (w.Name == "editor") != (w.WorkspaceState == api.WorkerRosterWorkspaceStateUnreadable) {
					t.Errorf("%s is shown as %s", w.Name, w.WorkspaceState)
				}
			}
			if len(board) != 3 {
				t.Errorf("board lists %d workers, want 3", len(board))
			}
			plan, err = roster.MergePlan(ctx, h.parent, nil)
			if err != nil || plan.PendingCount != 0 || !slices.Contains(plan.UnreadableWorkers, "author") || !slices.Contains(plan.UnreadableWorkers, "reviewer") {
				t.Errorf("plan without the jobs of settled rounds = %+v, %v", plan, err)
			}
		})
	}
}
