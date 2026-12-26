package workerrecords_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerWritesValidateWholeLists(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	bad := []string{"first", " "}
	profile := api.WorkerTaskCharter{Goal: "survey", Constraints: bad}
	for _, spec := range []workerrecords.WorkerSpec{
		{Files: bad}, {Criteria: bad}, {Charter: profile},
	} {
		spec.Name, spec.AgentType, spec.ScopeMode = "survey", "implementer", workerrecords.ScopeWrite
		_, err := f.store.CreateWorker(ctx, f.coord, op("invalid"), spec)
		var invalid *workerrecords.TextListError
		if !errors.As(err, &invalid) || invalid.Index != 1 {
			t.Fatalf("create with invalid list: %v", err)
		}
	}
	w := f.createWorker(t, "create", workerrecords.WorkerSpec{Name: "survey"})
	_, err := f.store.SetCharter(ctx, f.coord, op("invalid-charter"), w.WorkerID, profile)
	var invalid *workerrecords.TextListError
	if !errors.As(err, &invalid) || invalid.Index != 1 {
		t.Fatalf("set invalid charter: %v", err)
	}
	for _, raw := range []string{"null", "[]"} {
		_, err := f.db.ExecContext(ctx, "UPDATE workers SET files_json=?,criteria_json=?,charter_json='{}' WHERE id=?", raw, raw, w.WorkerID)
		testutil.FailErr(t, "store absent instructions", err)
		row, err := f.store.Worker(ctx, f.coord, w.WorkerID)
		testutil.FailErr(t, "read absent instructions", err)
		if len(row.Files)+len(row.Criteria) != 0 {
			t.Errorf("absent instructions produced %+v", row)
		}
	}
}

func TestRoundWritesRejectDamagedCharter(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	w, child := f.workerWithRound(t, "surveyor", "child", "job")
	if _, ok, err := f.store.RoundFrame(ctx, child); err != nil || !ok || f.store.CachedRoundFrameCount() != 1 {
		t.Fatalf("first frame ok=%t err=%v", ok, err)
	}
	for _, raw := range []string{`{"goal":"ask","goal":"answer"}`, `{"Goal":"answer"}`, `{"goal":42}`} {
		_, err := f.db.ExecContext(ctx, "UPDATE workers SET charter_json=? WHERE id=?", raw, w.WorkerID)
		testutil.FailErr(t, "damage charter", err)
		if _, ok, err := f.store.RoundFrame(ctx, child); !errors.Is(err, db.ErrDamaged) || ok || f.store.CachedRoundFrameCount() != 0 {
			t.Fatalf("damaged frame ok=%t err=%v", ok, err)
		}
		_, err = f.store.AppendMessage(ctx, f.coord, op("message"), w.WorkerID, workerrecords.MessageSpec{Body: "survey"})
		wantErr(t, "append to damaged round", err, db.ErrDamaged)
	}
	f.settle(t, "job", "")
	f.insertJob(t, "second", coordSession, "child", "pending")
	_, err := f.store.StartRound(ctx, f.coord, op("start"), w.WorkerID, workerrecords.RoundStart{
		JobID: "second", ExecutionTarget: "local", Instruction: "inspect", Goal: "replace",
	})
	wantErr(t, "start damaged round", err, db.ErrDamaged)
	rounds, err := f.store.Rounds(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "read rounds", err)
	if len(rounds) != 1 {
		t.Fatalf("round count = %d", len(rounds))
	}
}
