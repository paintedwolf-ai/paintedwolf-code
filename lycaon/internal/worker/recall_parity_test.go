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

func completeAndSettleRound(t *testing.T, f *workerToolsFixture, jobID string) {
	t.Helper()
	report, _ := json.Marshal(api.WorkerResult{
		Status:           "complete",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`, string(report), now, jobID)
	testutil.FailErr(t, "complete job", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now)
	testutil.FailErr(t, "insert result", err)
	_, err = db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), JobID: jobID,
	})
	testutil.FailErr(t, "settle round", err)
}

func assertWorkerHistoryDenied(t *testing.T, reg *tools.DefaultRegistry, deniedCtx tools.ToolContext, contArgsByDim map[string]map[string]any) {
	t.Helper()
	helpRaw, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help"},
	}, deniedCtx)
	testutil.FailErr(t, "help listing under revoked reach", err)
	var helpRes recall.Result
	testutil.FailErr(t, "decode help listing", json.Unmarshal([]byte(helpRaw), &helpRes))
	views, _ := helpRes.Record.Data.(map[string]any)["views"].([]any)
	for _, item := range views {
		if entry, ok := item.(map[string]any); ok && entry["view"] == "worker.history" {
			t.Fatalf("denied worker.history leaked in help listing: %#v", views)
		}
	}
	assertDenied := func(label string, args map[string]any) {
		_, err := reg.Run(t.Context(), recall.ToolName, args, deniedCtx)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
			t.Fatalf("%s: expected RECALL_SCOPE_NOT_PERMITTED, got %v", label, err)
		}
	}
	assertDenied("help detail", map[string]any{
		"record": map[string]any{"view": "help", "params": map[string]any{"view": "worker.history"}},
	})
	assertDenied("direct request", map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "surveyor"}},
	})
	for _, dim := range []string{"messages", "rounds"} {
		assertDenied("revoked "+dim+" continuation", contArgsByDim[dim])
	}
}

func TestWorkerHistoryRealDomainParityAndUnreadPreservation(t *testing.T) {
	f := newWorkerToolsFixture(t)
	childActor := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
	f.deliver(t, "job-01")
	for i := 2; i <= 25; i++ {
		_, err := f.run(t, InstructWorkerTool, fmt.Sprintf("inst-%02d", i), map[string]any{
			"worker": "surveyor", "instructions": fmt.Sprintf("round %02d", i),
		})
		testutil.FailErr(t, "instruct", err)
		completeAndSettleRound(t, f, latestJob(t, f.db))
	}
	// Start and settle round 26 without a subsequent instruction so its result
	// remains genuinely outstanding and unaccounted.
	_, err := f.run(t, InstructWorkerTool, "inst-26", map[string]any{
		"worker": "surveyor", "instructions": "round 26",
	})
	testutil.FailErr(t, "instruct 26", err)
	outstandingJob := latestJob(t, f.db)
	completeAndSettleRound(t, f, outstandingJob)

	wantUnreadSeqs := make([]int64, 0, 30)
	for i := range 30 {
		receipt, err := f.records.AppendMessage(t.Context(), childActor, workerrecords.Op{ID: fmt.Sprintf("wmsg-%02d", i)}, f.workerID, workerrecords.MessageSpec{
			Body: fmt.Sprintf("msg-%02d %s", i, strings.Repeat("z", 700)),
		})
		testutil.FailErr(t, "worker msg", err)
		wantUnreadSeqs = append(wantUnreadSeqs, receipt.Seq)
	}

	// Capture baseline unread and result-accounting state before any recall read.
	unreadBefore, err := f.records.UnreadCoordinatorCount(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "unread before", err)
	deliveredBefore, err := f.records.DeliveredThrough(t.Context(), f.coord, f.workerID, "coord")
	testutil.FailErr(t, "delivered before", err)
	latestRoundBefore, latestDispBefore, ok, err := f.records.LatestSettledResult(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "latest settled before", err)
	if !ok || latestRoundBefore.JobID != outstandingJob || latestDispBefore.ResultID != "result-"+outstandingJob || latestDispBefore.AccountedAt != "" {
		t.Fatalf("expected outstanding unaccounted result for %s: ok=%v round=%+v disp=%+v",
			outstandingJob, ok, latestRoundBefore, latestDispBefore)
	}
	dispsBefore, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions before", err)
	if unreadBefore != 30 || deliveredBefore != 0 {
		t.Fatalf("unexpected baseline unread state: count=%d delivered=%d", unreadBefore, deliveredBefore)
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
	// and verify exact parity with legacy worker_history for both.
	contArgsByDim := make(map[string]map[string]any, 2)
	for _, dim := range []string{"messages", "rounds"} {
		cont := recP1.Record.NextRequests[dim]
		contRaw, err := json.Marshal(cont)
		testutil.FailErr(t, "marshal "+dim, err)
		var contArgs map[string]any
		testutil.FailErr(t, "unmarshal "+dim, json.Unmarshal(contRaw, &contArgs))
		contArgsByDim[dim] = contArgs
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

	// 3. Reading page 1 and both continuations leaves exact unread identities,
	// unread watermark, outstanding result accounting, and dispositions unchanged.
	unreadAfter, err := f.records.UnreadCoordinatorCount(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "unread after", err)
	deliveredAfter, err := f.records.DeliveredThrough(t.Context(), f.coord, f.workerID, "coord")
	testutil.FailErr(t, "delivered after", err)
	if unreadAfter != unreadBefore || deliveredAfter != deliveredBefore {
		t.Fatalf("unread state mutated: count %d->%d delivered %d->%d",
			unreadBefore, unreadAfter, deliveredBefore, deliveredAfter)
	}
	unreadPage, err := f.records.OpenPageBounded(t.Context(), f.coord, f.workerID, 0, 50, 1<<20)
	testutil.FailErr(t, "open unread page", err)
	gotUnreadSeqs := make([]int64, 0, len(unreadPage.Messages))
	for _, msg := range unreadPage.Messages {
		gotUnreadSeqs = append(gotUnreadSeqs, msg.Seq)
	}
	if !reflect.DeepEqual(gotUnreadSeqs, wantUnreadSeqs) {
		t.Fatalf("unread message identities changed:\ngot=%v\nwant=%v", gotUnreadSeqs, wantUnreadSeqs)
	}
	_, latestDispAfter, okAfter, err := f.records.LatestSettledResult(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "latest settled after", err)
	if !okAfter || !reflect.DeepEqual(latestDispAfter, latestDispBefore) || latestDispAfter.AccountedAt != "" {
		t.Fatalf("outstanding result accounting changed: before=%+v after=%+v", latestDispBefore, latestDispAfter)
	}
	dispsAfter, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions after", err)
	if !reflect.DeepEqual(dispsAfter, dispsBefore) {
		t.Fatalf("dispositions mutated:\nbefore=%+v\nafter=%+v", dispsBefore, dispsAfter)
	}

	// 4. Denied worker.history stays denied via help listing, help detail, direct
	// dispatch, and replay of both previously issued continuation requests.
	deniedCtx := tctx
	deniedCtx.Turn.TurnOfferedToolNames = []string{"recall"}
	assertWorkerHistoryDenied(t, f.reg, deniedCtx, contArgsByDim)
}
