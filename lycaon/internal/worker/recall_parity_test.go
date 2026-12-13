package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerHistoryRealDomainParityAndUnreadPreservation(t *testing.T) {
	f := newWorkerToolsFixture(t)
	childActor := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
	f.deliver(t, "job-01")
	for i := 2; i <= 25; i++ {
		_, err := f.run(t, InstructWorkerTool, fmt.Sprintf("inst-%02d", i), map[string]any{
			"worker": "surveyor", "instructions": fmt.Sprintf("round %02d", i),
		})
		testutil.FailErr(t, "instruct", err)
		created := latestJob(t, f.db)
		report, _ := json.Marshal(api.WorkerResult{
			Status:           "complete",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		})
		now := timelayout.Format(time.Now().UTC())
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`, string(report), now, created)
		testutil.FailErr(t, "complete job", err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+created, created, now)
		testutil.FailErr(t, "insert result", err)
		_, err = db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now), JobID: created,
		})
		testutil.FailErr(t, "settle round", err)
	}
	_, err := f.run(t, InstructWorkerTool, "inst-26", map[string]any{
		"worker": "surveyor", "instructions": "round 26",
	})
	testutil.FailErr(t, "instruct 26", err)
	for i := range 30 {
		_, err := f.records.AppendMessage(t.Context(), childActor, workerrecords.Op{ID: fmt.Sprintf("wmsg-%02d", i)}, f.workerID, workerrecords.MessageSpec{
			Body: fmt.Sprintf("msg-%02d %s", i, strings.Repeat("z", 700)),
		})
		testutil.FailErr(t, "worker msg", err)
	}

	// Bind worker.history directly to the real domain WorkerHistoryHandler.
	svc := recall.NewService(f.db, f.root)
	testutil.FailErr(t, "bind worker.history", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		WorkerHistory: WorkerHistoryHandler(WorkerToolDeps{Ops: f.ops}),
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(f.reg, svc))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "rec-1"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{"recall", WorkerHistoryTool}},
	}

	// 1. Page 1 exact parity between legacy worker_history and recall worker.history.
	legacyP1Raw, err := f.run(t, WorkerHistoryTool, "leg-1", map[string]any{"worker": "surveyor"})
	testutil.FailErr(t, "legacy p1", err)
	recP1Raw, err := f.reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "surveyor"}},
	}, tctx)
	testutil.FailErr(t, "recall p1", err)
	var legacyP1 any
	var recP1 recall.Result
	testutil.FailErr(t, "decode legacy p1", json.Unmarshal([]byte(legacyP1Raw), &legacyP1))
	testutil.FailErr(t, "decode recall p1", json.Unmarshal([]byte(recP1Raw), &recP1))
	if !reflect.DeepEqual(recP1.Record.Data, legacyP1) {
		t.Fatalf("page 1 parity mismatch:\nrecall=%#v\nlegacy=%#v", recP1.Record.Data, legacyP1)
	}
	if len(recP1.Record.NextRequests) != 2 || recP1.Record.NextRequests["messages"] == nil || recP1.Record.NextRequests["rounds"] == nil {
		t.Fatalf("expected independent messages and rounds continuations: %+v", recP1.Record.NextRequests)
	}

	// 2. Independently follow messages (before) and rounds (before_round) continuations
	// and verify exact parity with legacy worker_history for both!
	for _, dim := range []string{"messages", "rounds"} {
		cont := recP1.Record.NextRequests[dim]
		contRaw, err := json.Marshal(cont)
		testutil.FailErr(t, "marshal "+dim, err)
		var contArgs map[string]any
		testutil.FailErr(t, "unmarshal "+dim, json.Unmarshal(contRaw, &contArgs))
		contParams := contArgs["record"].(map[string]any)["params"].(map[string]any)

		legNext, err := f.run(t, WorkerHistoryTool, "leg-"+dim, contParams)
		testutil.FailErr(t, "legacy "+dim, err)
		recNext, err := f.reg.Run(t.Context(), recall.ToolName, contArgs, tctx)
		testutil.FailErr(t, "recall "+dim, err)
		var legObj any
		var recObj recall.Result
		testutil.FailErr(t, "decode leg "+dim, json.Unmarshal([]byte(legNext), &legObj))
		testutil.FailErr(t, "decode rec "+dim, json.Unmarshal([]byte(recNext), &recObj))
		if !reflect.DeepEqual(recObj.Record.Data, legObj) {
			t.Fatalf("%s continuation parity mismatch:\nrecall=%#v\nlegacy=%#v", dim, recObj.Record.Data, legObj)
		}
	}

	// 3. Reading via recall NEVER clears unread messages or accounts for pending results.
	unread, err := f.records.OpenPageBounded(t.Context(), f.coord, f.workerID, 0, 5, workerrecords.MaxHistoryPageBytes)
	testutil.FailErr(t, "check unread after recall", err)
	if len(unread.Messages) != 5 {
		t.Fatalf("recall worker.history cleared unread worker messages: got %d", len(unread.Messages))
	}

	// 4. Denied worker.history stays denied via help and continuation.
	deniedCtx := tctx
	deniedCtx.Turn.TurnOfferedToolNames = []string{"recall"}
	_, err = f.reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "surveyor"}},
	}, deniedCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED for denied worker.history, got %v", err)
	}
}
