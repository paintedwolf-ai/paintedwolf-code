package workerops_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDamagedWorkerInstructions(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"files", `{}`}, {"files", `["x",42]`}, {"files", `["x",null]`}, {"files", `[" "]`},
		{"criteria", `{}`}, {"criteria", `["x",42]`}, {"criteria", `["x",null]`}, {"criteria", `[" "]`},
		{"charter", `[]`}, {"charter", `{"goal":42}`}, {"charter", `{"goal":null}`},
		{"charter", `{"done_when":["x",null]}`}, {"charter", `{"constraints":{}}`},
	} {
		t.Run(tc.field+"/"+tc.value, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t)
			healthy, err := f.records.CreateWorker(ctx, f.coord, op("peer"), workerrecords.WorkerSpec{Name: "peer", AgentType: "implementer", ScopeMode: "write", Files: []string{"good"}})
			testutil.FailErr(t, "create peer", err)
			f.job(t, "active", api.WorkerStatusRunning, "")
			_, err = f.records.AdmitRound(ctx, f.coord, op("active"), f.workerID, workerrecords.RoundSpec{JobID: "active", ExecutionTarget: "local"})
			testutil.FailErr(t, "start active round", err)
			_, err = f.db.ExecContext(ctx, "UPDATE workers SET "+tc.field+"_json=? WHERE id=?", tc.value, f.workerID)
			testutil.FailErr(t, "damage instructions", err)
			worker := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
			_, selfErr := f.records.Self(ctx, worker)
			_, resolveErr := f.records.Resolve(ctx, f.coord, "surveyor")
			_, byIDErr := f.records.Worker(ctx, f.coord, f.workerID)
			for _, err := range []error{selfErr, resolveErr, byIDErr} {
				if !errors.Is(err, db.ErrDamaged) {
					t.Errorf("read without damage: %v", err)
				}
			}
			workers, err := f.records.Workers(ctx, f.coord)
			testutil.FailErr(t, "list workers", err)
			if len(workers) != 2 {
				t.Fatalf("roster length=%d", len(workers))
			}
			for _, w := range workers {
				snap, err := f.svc.Reader.ReadBounded(ctx, f.coord, w, 1)
				testutil.FailErr(t, "read roster", err)
				switch w.ID {
				case healthy.WorkerID:
					if len(w.Files) != 1 || w.Files[0] != "good" || !snap.View.Admits(workerstate.OpInstruct) {
						t.Errorf("peer lost instructions: %+v", snap)
					}
				case f.workerID:
					if snap.View.State != workerstate.Recovering || snap.View.Admits(workerstate.OpInstruct) || !snap.View.Admits(workerstate.OpCancel) {
						t.Errorf("damaged state %+v", snap.View)
					}
				default:
					t.Fatalf("unknown worker %s", w.ID)
				}
			}
			_, err = f.svc.Instruct(ctx, f.coord, op("instruction"), workerops.Instruction{Worker: "surveyor", Instructions: "inspect", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1}, f.enqueue("other"))
			if !errors.Is(err, db.ErrDamaged) || len(f.enqueued) != 0 {
				t.Errorf("instruct error=%v enqueued=%d", err, len(f.enqueued))
			}
			stop, err := f.svc.Stop(ctx, f.coord, op("stop"), "surveyor", "", func(_ context.Context, id string) error {
				f.settle(t, id, "", "")
				return nil
			})
			testutil.FailErr(t, "stop", err)
			if stop.JobID != "active" {
				t.Fatalf("stopped %q", stop.JobID)
			}
			f.job(t, "new", api.WorkerStatusPending, "")
			_, err = f.records.AdmitRound(ctx, f.coord, op("another"), f.workerID, workerrecords.RoundSpec{JobID: "new", ExecutionTarget: "local"})
			if !errors.Is(err, db.ErrDamaged) {
				t.Fatalf("another round error=%v", err)
			}
			_, err = f.records.Close(ctx, f.coord, op("close"), f.workerID, "withdrawn")
			testutil.FailErr(t, "close", err)
		})
	}
}
