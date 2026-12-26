package workerplan_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestDamagedPlanDoesNotLoseCriteriaOrAdmitItsWorker(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(gatesPlan, `[
		{"id":"w1","title":"First","files":["pkg/a.go"]},
		{"id":"w2","title":"Second","files":["pkg/b.go"]}
	]`)
	ctx := t.Context()
	_, err := env.plan(t, "seed", gatesPlan)
	testutil.FailErr(t, "plan", err)
	w, _, _, err := env.prepare(t, "w1")
	testutil.FailErr(t, "prepare first", err)
	_, err = env.db.ExecContext(ctx, "UPDATE workers SET criteria_json='[null]' WHERE id=?", w.ID)
	testutil.FailErr(t, "damage criteria", err)
	rows, err := env.records.ByBlueprint(ctx, env.coord, gatesPlan)
	testutil.FailErr(t, "read blueprint workers", err)
	if len(rows) != 2 {
		t.Fatalf("listed %d workers", len(rows))
	}
	for _, row := range rows {
		if (row.ID == w.ID) != (row.Damage != nil) {
			t.Fatalf("wrong damage on %+v", row)
		}
	}
	if _, _, _, err := env.prepare(t, "w1"); !errors.Is(err, db.ErrDamaged) {
		t.Errorf("prepare damaged worker: %v", err)
	}
	if _, _, found, err := env.prepare(t, "w2"); err != nil || !found {
		t.Errorf("prepare peer: found=%v err=%v", found, err)
	}
	if _, err := env.plan(t, "reconcile", gatesPlan); !errors.Is(err, db.ErrDamaged) {
		t.Errorf("reconcile damaged worker: %v", err)
	}
	if ok, err := env.svc.CloseoutComplete(ctx, env.coord.SessionID); ok || !errors.Is(err, db.ErrDamaged) {
		t.Errorf("closeout complete=%v err=%v", ok, err)
	}
	if _, err := env.svc.SessionWorkIDs(ctx, env.coord.SessionID); !errors.Is(err, db.ErrDamaged) {
		t.Errorf("work scope: %v", err)
	}
	_, err = env.records.Close(ctx, env.coord, workerrecords.Op{ID: "withdraw"}, w.ID, workerrecords.CloseWithdrawn)
	testutil.FailErr(t, "withdraw", err)
	_, err = env.svc.SessionWorkIDs(ctx, env.coord.SessionID)
	testutil.FailErr(t, "work scope after withdrawal", err)
}
