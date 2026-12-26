package worker

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerroster"
)

func TestBoardResultsReachableByHandle(t *testing.T) {
	for _, phase := range []string{"legacy", "working"} {
		t.Run(phase, func(t *testing.T) {
			h := overlayNewDispositionHarness(t, map[string][]byte{"file.txt": []byte("base")})
			q := h.svcs.Queue
			h.merge.Sessions = q
			_, _, handle := h.createWorkerAndRound(t, "editor", "implementer", "write", "edit", []string{"file.txt"}, map[string][]byte{"file.txt": []byte("changed")})
			ctx := t.Context()
			if phase == "legacy" {
				_, err := h.sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET checkpoint_id='' WHERE job_id='edit'`)
				testutil.FailErr(t, "record uncheckpointed job", err)
			} else {
				_, err := h.runTool(t, InstructWorkerTool, "instruct", map[string]any{"worker": "editor", "instructions": "revise", "agent_type": "implementer"})
				testutil.FailErr(t, "instruct", err)
			}
			tasks, err := q.ListBySession(ctx, "", h.parent)
			testutil.FailErr(t, "jobs", err)
			roster := workerroster.Source{Reader: h.ops.Reader}
			plan, err := roster.MergePlan(ctx, h.parent, tasks)
			testutil.FailErr(t, "selection", err)
			if len(plan.Entries) != 1 || plan.Entries[0].OverlayID != handle || len(plan.Entries[0].ChangedPaths) != 1 {
				t.Fatalf("board %+v", plan)
			}
			entry := plan.Entries[0]
			raw, err := h.runTool(t, WorkerHistoryTool, "history", map[string]any{"worker": entry.Worker})
			testutil.FailErr(t, "history", err)
			var page struct {
				Rounds []struct {
					Handle  string `json:"overlay_id"`
					Changed bool   `json:"changed"`
				} `json:"rounds"`
			}
			testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &page))
			for _, r := range page.Rounds {
				if r.Handle == handle && !r.Changed {
					t.Errorf("history reports no changes in result %s carrying %v", handle, entry.ChangedPaths)
				}
			}
			_, err = h.runTool(t, "preview_overlay", "preview", map[string]any{"overlay_id": entry.OverlayID})
			testutil.FailErr(t, "preview result on board", err)
		})
	}
}
