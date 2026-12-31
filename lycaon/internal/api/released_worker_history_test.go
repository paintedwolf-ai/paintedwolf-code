package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestReleasedWorkerHistoryAndDecisions(t *testing.T) {
	testdbfixture.ReleasedWorkers(t, func(t *testing.T, store *db.Store, project string) {
		ctx := t.Context()
		records := workerrecords.New(store)
		services := worker.NewSQLServices(store, 1)
		reader := workerops.NewReader(records, services.Tasks, nil, nil, nil)
		ops := &workerops.Service{Reader: reader}
		reg := tools.NewDefaultRegistry()
		testutil.FailErr(t, "register worker tools", worker.RegisterWorkerTools(reg, worker.WorkerToolDeps{
			Ops: ops, Queue: services.Queue, Tasks: services.Tasks, Plan: plantest.New(t, plantest.Deps(records)),
			ComposePrompt: func(_ context.Context, _ tools.ToolContext, _ string, brief wire.WorkerTaskCharter, task *wire.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
				if task != nil && task.Prompt != "" {
					return task.Prompt, nil
				}
				return brief.Goal, nil
			},
		}))
		actor := workerrecords.Actor{SessionID: "coord", PrincipalID: "coord", Role: workerrecords.RoleCoordinator}
		workers, err := records.Workers(ctx, actor)
		testutil.FailErr(t, "read workers", err)
		if len(workers) != 6 {
			t.Fatalf("workers = %v", workers)
		}
		for _, w := range workers {
			full, err := reader.Read(ctx, actor, w)
			testutil.FailErr(t, "read all rounds", err)
			bounded, err := reader.ReadBounded(ctx, actor, w, 0)
			testutil.FailErr(t, "read bounded rounds", err)
			round, ok := full.LatestResult()
			if !ok || round.ResultID != "result-"+round.JobID {
				t.Fatalf("missing result for %s: %+v", w.ID, round)
			}
			id := round.JobID
			waiting := id == "waiting" || id == "shared" || id == "captured"
			for _, snap := range []workerops.Snapshot{full, bounded} {
				latest, found := snap.LatestResult()
				if !found || latest.ResultID != round.ResultID || snap.Facts.OpenChanges != waiting {
					t.Fatalf("%s latest %+v, facts %+v", id, latest, snap.Facts)
				}
				for _, op := range []workerstate.Operation{workerstate.OpPreview, workerstate.OpPromote, workerstate.OpReject, workerstate.OpShelve} {
					if snap.View.Admits(op) != waiting {
						t.Fatalf("%s: %s in %+v", id, op, snap.View)
					}
				}
				prior, hasPrior := snap.LatestChanged()
				if hasPrior && prior.SealedCheckpoint() != "" {
					t.Fatalf("%s invented publication %+v", id, prior)
				}
			}
			row, err := (&Workers{tasks: services.Tasks}).projectHistoryRound(ctx, actor, round, full.Dispositions)
			testutil.FailErr(t, "project history", err)
			out, err := reg.Run(ctx, worker.WorkerHistoryTool, map[string]any{"worker": w.Name}, tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: project, ToolCallID: "read-" + id},
				Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			})
			testutil.FailErr(t, "worker history", err)
			var history struct {
				Rounds []struct {
					Changed *bool  `json:"changed"`
					Handle  string `json:"overlay_id"`
				} `json:"rounds"`
			}
			testutil.FailErr(t, "decode worker history", json.Unmarshal([]byte(out), &history))
			if len(history.Rounds) != 1 || history.Rounds[0].Handle != row.ResultHandle || row.ResultHandle != round.ResultID {
				t.Fatalf("%s history %s, row %+v", id, out, row)
			}
			for _, changed := range []*bool{row.Changed, history.Rounds[0].Changed} {
				if (changed != nil) != (id == "saved") || (changed != nil && !*changed) {
					t.Fatalf("%s changed = %v", id, changed)
				}
			}
			if !waiting {
				continue
			}
			if row.ResultDisposition != "open" {
				t.Fatalf("%s disposition = %s", id, row.ResultDisposition)
			}
			for _, op := range []workerstate.Operation{workerstate.OpPreview, workerstate.OpPromote, workerstate.OpReject} {
				ref, unlock, err := ops.Result(ctx, actor, round.ResultID, op)
				testutil.FailErr(t, "open result", err)
				unlock()
				if ref.JobID != id {
					t.Fatalf("%s selected %s", op, ref.JobID)
				}
			}
			_, err = ops.Shelve(ctx, actor, workerrecords.Op{ID: "shelve-" + id}, round.ResultID, "keep for later")
			testutil.FailErr(t, "shelve pending result", err)
			after, err := reader.ReadBounded(ctx, actor, w, 0)
			testutil.FailErr(t, "read shelved result", err)
			if after.Facts.OpenChanges || !after.Facts.ShelvedChanges {
				t.Fatalf("%s after shelving %+v", id, after.Facts)
			}
		}
	})
}
