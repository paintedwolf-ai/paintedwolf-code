package workerplan_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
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
	peer, _, found, err := env.prepare(t, "w2")
	if err != nil || !found {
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
	env.startRound(t, peer.ID, "peer")
	svc := workerops.Service{Reader: workerops.Reader{Records: env.records}}
	roster, err := (workerroster.Source{Reader: svc.Reader}).Build(ctx, env.coord.SessionID)
	testutil.FailErr(t, "list planned legs", err)
	visible := false
	for i, row := range roster.Rows {
		if row.WorkerID == w.ID {
			visible = row.State == api.WorkerStateRecovering && row.Reason == workerstate.ReasonUnreadable && row.LatestJobID == "" && roster.Vars()[i]["reason"] == "instructions unreadable"
		}
	}
	if !visible {
		t.Fatalf("damaged leg missing: %+v", roster.Vars())
	}
	var stopped workerops.Stop
	err = db.InTx(ctx, env.db, db.New(env.db), nil, func(_ *db.Queries, tx *sql.Tx) (err error) {
		stopped, err = svc.StopTx(ctx, tx, env.coord, workerrecords.Op{ID: "withdraw"}, w.ID, "")
		return err
	})
	testutil.FailErr(t, "withdraw", err)
	if !stopped.Withdrawn || stopped.JobID != "" {
		t.Fatalf("withdraw=%+v", stopped)
	}
	env.settleRound(t, "peer")
	_, err = env.svc.SessionWorkIDs(ctx, env.coord.SessionID)
	testutil.FailErr(t, "work scope after withdrawal", err)
	_, err = env.plan(t, "replace", gatesPlan)
	testutil.FailErr(t, "plan again", err)
	next, _, found, err := env.prepare(t, "w1")
	testutil.FailErr(t, "prepare replacement", err)
	if !found || next.ID == w.ID || next.Damage != nil || len(next.Files) != 1 || next.Files[0] != "pkg/a.go" {
		t.Fatalf("replacement=%+v", next)
	}
	env.startRound(t, next.ID, "replacement")
	env.settleRound(t, "replacement")
}
