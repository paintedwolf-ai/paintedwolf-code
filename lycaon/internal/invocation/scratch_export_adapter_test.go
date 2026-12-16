package invocation_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingFirstOutcomeAdapter struct {
	inner     *invocation.ScratchExportOutcomeAdapter
	failWrite atomic.Bool
}

func (f *failingFirstOutcomeAdapter) RecordExportOutcome(ctx context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	if f.failWrite.Load() {
		return errors.New("simulated sqlite persistence failure")
	}
	return f.inner.RecordExportOutcome(ctx, sessionID, invocationID, outcome)
}

func (f *failingFirstOutcomeAdapter) LookupExportOutcome(ctx context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	return f.inner.LookupExportOutcome(ctx, sessionID, invocationID)
}

func TestScratchExportSQLiteAdapterAtomicSettlementPersistenceFailureAndRestartReplay(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "outcomes.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertSession(t, sqlDB, "s1", testdbseed.DefaultProjectID)

	recorder := invocation.NewSQLRecorder(sqlDB)
	store := invocation.NewOutcomeStore(sqlDB, dataDir)
	adapter := invocation.NewScratchExportOutcomeAdapter(store)
	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()

	contract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract not declared")
	}

	beginReceipt := func(msgID, callID string) string {
		t.Helper()
		args := map[string]any{"query": "auth", "save_as": callID + ".jsonl"}
		seedAssistantToolCall(t, sqlDB, "s1", msgID, callID, "recall", 1, args)
		rec, err := recorder.Begin(ctx, invocation.Start{
			ProjectID:          testdbseed.DefaultProjectID,
			SessionID:          "s1",
			AssistantMessageID: msgID,
			ToolCallID:         callID,
			ToolName:           "recall",
			Contract:           contract,
			Args:               args,
		})
		testutil.FailErr(t, "begin receipt "+callID, err)
		return rec.ID
	}

	// 1. Atomic single-write durable settlement into real SQLite invocation_outcomes
	// preserves Receipt AND full bounded ResponseBody (next_cursor + inventory_revision).
	r1 := beginReceipt("asst-1", "call-1")
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), adapter)
	wantEnvelope := `{"view":"scan.findings","next_cursor":"cur-2","next_offset":2,"inventory_revision":"rev-1","saved":{"path":"@scratch/part1.jsonl","format":"jsonl","bytes":14,"complete":false,"export_truncated":true}}`
	var frameCalls atomic.Int32
	receipt1, err := svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              "s1",
		InvocationID:           r1,
		ScratchRoot:            scratchDir,
		HostMetaRoot:           hostMetaDir,
		Destination:            "part1.jsonl",
		ConfiguredSpillCeiling: 64 << 20,
		Origin:                 scratchexport.OriginInput{Custody: scratchexport.CustodyLocal, SourceTool: "recall"},
		AuthorizeWrite:         func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			frameCalls.Add(1)
			rows := int64(2)
			return scratchexport.FramedPayload{
				Format:          scratchexport.FormatJSONL,
				Bytes:           []byte("{\"a\":1}\n{\"b\":2}\n"),
				Complete:        false,
				ExportTruncated: true,
				Rows:            &rows,
			}, nil
		},
		FormatResponse: func(scratchexport.Receipt) (string, error) {
			return wantEnvelope, nil
		},
	})
	testutil.FailErr(t, "publish part1 to SQLite", err)
	if receipt1.SavedPath != "@scratch/part1.jsonl" || frameCalls.Load() != 1 {
		t.Fatalf("unexpected receipt=%+v frameCalls=%d", receipt1, frameCalls.Load())
	}

	// Remove working copy, reopen a fresh OutcomeStore + Service (simulating restart),
	// and verify LookupReplay returns the full bounded ResponseBody with next_cursor
	// WITHOUT re-executing or recreating the file!
	testutil.FailErr(t, "remove part1.jsonl", os.Remove(filepath.Join(scratchDir, "part1.jsonl")))
	restartedSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), invocation.NewScratchExportOutcomeAdapter(invocation.NewOutcomeStore(sqlDB, dataDir)))
	_, replayed1, found1, err := restartedSvc.LookupReplay(ctx, "s1", r1, scratchDir, hostMetaDir, "part1.jsonl", func(context.Context, scratchexport.Destination) error { return nil })
	testutil.FailErr(t, "LookupReplay after restart and removal", err)
	if !found1 || !replayed1.Succeeded || replayed1.ResponseBody != wantEnvelope {
		t.Fatalf("replayed SQLite outcome lost fidelity: found=%v outcome=%+v", found1, replayed1)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "part1.jsonl")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("replay recreated removed part1.jsonl: %v", statErr)
	}

	// 2. Real SQLite persistence failure at outcome-recording boundary:
	// intentPublished retains Receipt + full bounded ResponseBody on disk;
	// subsequent LookupReplay/recovery against healthy SQLite settles the exact
	// bounded response into SQLite WITHOUT re-executing the producer!
	r2 := beginReceipt("asst-2", "call-2")
	faultAdapter := &failingFirstOutcomeAdapter{inner: adapter}
	faultAdapter.failWrite.Store(true)
	faultSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), faultAdapter)
	wantEnvelope2 := `{"view":"scan.findings","next_cursor":"cur-5","next_offset":5,"saved":{"path":"@scratch/recover.jsonl","format":"jsonl","bytes":8,"complete":true}}`
	var frameCalls2 atomic.Int32
	receipt2, pubErr := faultSvc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              "s1",
		InvocationID:           r2,
		ScratchRoot:            scratchDir,
		HostMetaRoot:           hostMetaDir,
		Destination:            "recover.jsonl",
		ConfiguredSpillCeiling: 64 << 20,
		Origin:                 scratchexport.OriginInput{Custody: scratchexport.CustodyLocal, SourceTool: "recall"},
		AuthorizeWrite:         func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			frameCalls2.Add(1)
			return scratchexport.FramedPayload{Format: scratchexport.FormatJSONL, Bytes: []byte("{\"ok\":1}\n"), Complete: true}, nil
		},
		FormatResponse: func(scratchexport.Receipt) (string, error) {
			return wantEnvelope2, nil
		},
	})
	if !errors.Is(pubErr, scratchexport.ErrOutcomePersistence) || receipt2.SavedPath != "@scratch/recover.jsonl" {
		t.Fatalf("expected ErrOutcomePersistence with published receipt, got receipt=%+v err=%v", receipt2, pubErr)
	}

	// Restore healthy SQLite persistence -> LookupReplay reconciles intentPublished
	// into SQLite and returns the exact bounded ResponseBody with 0 re-execution!
	faultAdapter.failWrite.Store(false)
	_, recovered2, found2, err := restartedSvc.LookupReplay(ctx, "s1", r2, scratchDir, hostMetaDir, "recover.jsonl", func(context.Context, scratchexport.Destination) error { return nil })
	testutil.FailErr(t, "LookupReplay reconciles persisted intent into SQLite", err)
	if !found2 || !recovered2.Succeeded || recovered2.ResponseBody != wantEnvelope2 || frameCalls2.Load() != 1 {
		t.Fatalf("recovery lost bounded response or re-executed: found=%v out=%+v calls=%d", found2, recovered2, frameCalls2.Load())
	}
	// Verify SQLite row is now durably settled!
	stored2, ok2, err := adapter.LookupExportOutcome(ctx, "s1", r2)
	testutil.FailErr(t, "SQLite LookupExportOutcome after reconciliation", err)
	if !ok2 || stored2.ResponseBody != wantEnvelope2 {
		t.Fatalf("SQLite row not reconciled: ok=%v stored=%+v", ok2, stored2)
	}

	// 3. Post-consumption export failure (ErrRecordTooLarge) is persisted atomically
	// into SQLite with bounded fallback ResponseBody (operation_completed=true,
	// rerun_operation=false) and replays cleanly across restart without turning
	// into a fresh tool rejection!
	r3 := beginReceipt("asst-3", "call-3")
	_, failErr := svc.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              "s1",
		InvocationID:           r3,
		ScratchRoot:            scratchDir,
		HostMetaRoot:           hostMetaDir,
		Destination:            "too-big.json",
		ConfiguredSpillCeiling: 10,
		Origin:                 scratchexport.OriginInput{Custody: scratchexport.CustodyLocal, SourceTool: "recall"},
		AuthorizeWrite:         func(context.Context, scratchexport.Destination) error { return nil },
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{}, scratchexport.ErrRecordTooLarge
		},
		FallbackResponse: func(exportErr error) string {
			return scratchexport.AttachExportFailure(`{"hits":[{"id":"h1"}]}`, "too-big.json", exportErr)
		},
	})
	if !errors.Is(failErr, scratchexport.ErrRecordTooLarge) {
		t.Fatalf("expected ErrRecordTooLarge, got %v", failErr)
	}
	_, replayed3, found3, err := restartedSvc.LookupReplay(ctx, "s1", r3, scratchDir, hostMetaDir, "too-big.json", func(context.Context, scratchexport.Destination) error { return nil })
	testutil.FailErr(t, "LookupReplay of post-consumption failure must NOT error", err)
	if !found3 || replayed3.Succeeded {
		t.Fatalf("expected recorded failure outcome, got found=%v out=%+v", found3, replayed3)
	}
	var fb struct {
		ExportError struct {
			Code               string `json:"code"`
			OperationCompleted bool   `json:"operation_completed"`
			RerunOperation     bool   `json:"rerun_operation"`
		} `json:"export_error"`
	}
	testutil.FailErr(t, "unmarshal SQLite fallback ResponseBody", json.Unmarshal([]byte(replayed3.ResponseBody), &fb))
	if fb.ExportError.Code != "SCRATCH_EXPORT_RECORD_TOO_LARGE" || !fb.ExportError.OperationCompleted || fb.ExportError.RerunOperation {
		t.Fatalf("unexpected SQLite fallback export_error: %+v", fb.ExportError)
	}
}

func TestScratchExportAdapterComposesWithOrdinarySettlementAndPreservesFirstTerminalExport(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "compose.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertSession(t, sqlDB, "s1", testdbseed.DefaultProjectID)

	recorder := invocation.NewSQLRecorder(sqlDB)
	store := invocation.NewOutcomeStore(sqlDB, dataDir)
	adapter := invocation.NewScratchExportOutcomeAdapter(store)
	contract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract not declared")
	}

	beginRecall := func(msgID, callID string) (string, invocation.OutcomeTuple) {
		t.Helper()
		args := map[string]any{"view": "scan.findings", "save_as": callID + ".jsonl"}
		seedAssistantToolCall(t, sqlDB, "s1", msgID, callID, "recall", 1, args)
		rec, err := recorder.Begin(ctx, invocation.Start{
			ProjectID:          testdbseed.DefaultProjectID,
			SessionID:          "s1",
			AssistantMessageID: msgID,
			ToolCallID:         callID,
			ToolName:           "recall",
			Contract:           contract,
			Args:               args,
		})
		testutil.FailErr(t, "begin "+callID, err)
		return rec.ID, invocation.OutcomeTuple{
			ReceiptID:          rec.ID,
			SessionID:          "s1",
			ProjectID:          testdbseed.DefaultProjectID,
			AssistantMessageID: msgID,
			ToolCallID:         callID,
			ToolName:           "recall",
			ViewName:           "scan.findings",
			ArgsDigest:         rec.ArgsDigest,
		}
	}

	// 1. Export recorded BEFORE ordinary SettleWithOutcome on a scoped recall view:
	// UpsertInvocationOutcome must preserve all 6 export_* columns AND update view_name!
	r1, tuple1 := beginRecall("asst-c1", "call-c1")
	firstBody := `{"view":"scan.findings","next_cursor":"cur-10","saved":{"path":"@scratch/c1.jsonl","format":"jsonl","bytes":42,"complete":false,"export_truncated":true}}`
	firstReceipt := scratchexport.Receipt{
		RelPath:   "c1.jsonl",
		SavedPath: "@scratch/c1.jsonl",
		Format:    scratchexport.FormatJSONL,
		Bytes:     42,
		Complete:  false,
	}
	firstExport := scratchexport.NewExportSuccess(firstReceipt)
	firstExport.ResponseBody = firstBody
	testutil.FailErr(t, "RecordExportOutcome before SettleWithOutcome", adapter.RecordExportOutcome(ctx, "s1", r1, firstExport))

	_, err := store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status:       api.InvocationStatusCompleted,
		Invoked:      true,
		EvidenceKind: string(contract.Evidence()),
		EvidenceRef:  "msg-c1",
	}, invocation.OutcomeRecord{
		Tuple:     tuple1,
		Outcome:   api.ToolResultOutcomeCompleted,
		FactsJSON: `{"source":"scan.findings"}`,
	}, []byte(firstBody))
	testutil.FailErr(t, "SettleWithOutcome after export", err)

	// Duplicate receipt settlement must return SettlementRefusedError and leave
	// original view_name, facts, and export fields completely unchanged!
	var refused *invocation.SettlementRefusedError
	if _, dupErr := store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status:       api.InvocationStatusCompleted,
		Invoked:      true,
		EvidenceKind: string(contract.Evidence()),
		EvidenceRef:  "msg-c1-dup",
	}, invocation.OutcomeRecord{
		Tuple:     tuple1,
		Outcome:   api.ToolResultOutcomeCompleted,
		FactsJSON: `{"source":"clobbered"}`,
	}, []byte(`{"clobbered":true}`)); !errors.As(dupErr, &refused) {
		t.Fatalf("duplicate SettleWithOutcome err = %v, want *invocation.SettlementRefusedError", dupErr)
	}

	// Attempting to overwrite first terminal success with a failure must be ignored.
	testutil.FailErr(t, "second RecordExportOutcome (failure after success)", adapter.RecordExportOutcome(ctx, "s1", r1, scratchexport.ExportOutcome{
		Destination:  "@scratch/c1.jsonl",
		Succeeded:    false,
		ErrorCode:    "SCRATCH_EXPORT_EXISTS",
		ErrorDetail:  "should not overwrite terminal success",
		ResponseBody: `{"error":"overwrite"}`,
	}))

	// Restart lookup via fresh OutcomeStore + adapter verifies tuple, view_name, facts, and first terminal export!
	freshStore := invocation.NewOutcomeStore(sqlDB, dataDir)
	freshAdapter := invocation.NewScratchExportOutcomeAdapter(freshStore)
	loaded1, err := freshStore.LoadByTuple(ctx, tuple1, allowOutcomeAuth)
	testutil.FailErr(t, "freshStore.LoadByTuple after restart", err)
	if loaded1.Record.Tuple.ViewName != "scan.findings" || loaded1.Record.Export.Status != "succeeded" || loaded1.Record.Export.RelPath != "c1.jsonl" {
		t.Fatalf("ordinary settlement clobbered view_name or export fields: %+v", loaded1.Record)
	}
	if loaded1.Record.FactsJSON != `{"source":"scan.findings"}` || len(loaded1.Body) != 0 {
		t.Fatalf("facts or exported body omission lost: facts=%q body=%q", loaded1.Record.FactsJSON, string(loaded1.Body))
	}
	exp1, ok1, err := freshAdapter.LookupExportOutcome(ctx, "s1", r1)
	testutil.FailErr(t, "freshAdapter.LookupExportOutcome", err)
	if !ok1 || !exp1.Succeeded || exp1.ResponseBody != firstBody {
		t.Fatalf("first terminal success not preserved: ok=%v exp=%+v", ok1, exp1)
	}

	// 2. Late export failure recorded AFTER ordinary SettleWithOutcome, then a
	// second RecordExportOutcome attempting to replace it with success:
	// first terminal failure must stay immutable!
	r2, tuple2 := beginRecall("asst-c2", "call-c2")
	lateFailBody := `{"view":"scan.findings","export_error":{"code":"SCRATCH_EXPORT_QUOTA_EXCEEDED","operation_completed":true,"rerun_operation":false}}`
	_, err = store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status:       api.InvocationStatusCompleted,
		Invoked:      true,
		EvidenceKind: string(contract.Evidence()),
		EvidenceRef:  "msg-c2",
	}, invocation.OutcomeRecord{
		Tuple:     tuple2,
		Outcome:   api.ToolResultOutcomeCompleted,
		FactsJSON: `{"source":"scan.findings","late_fail":true}`,
	}, []byte(lateFailBody))
	testutil.FailErr(t, "SettleWithOutcome before late failure export", err)

	testutil.FailErr(t, "RecordExportOutcome late failure", adapter.RecordExportOutcome(ctx, "s1", r2, scratchexport.ExportOutcome{
		Destination:  "@scratch/c2.jsonl",
		Succeeded:    false,
		ErrorCode:    "SCRATCH_EXPORT_QUOTA_EXCEEDED",
		ErrorDetail:  "quota exceeded",
		ResponseBody: lateFailBody,
	}))
	testutil.FailErr(t, "second RecordExportOutcome (success after failure)", adapter.RecordExportOutcome(ctx, "s1", r2, scratchexport.ExportOutcome{
		Destination:  "@scratch/c2.jsonl",
		Succeeded:    true,
		Receipt:      &scratchexport.Receipt{SavedPath: "@scratch/c2.jsonl", Format: scratchexport.FormatJSONL, Bytes: 10, Complete: true},
		ResponseBody: `{"saved":{"path":"@scratch/c2.jsonl"}}`,
	}))

	exp2, ok2, err := freshAdapter.LookupExportOutcome(ctx, "s1", r2)
	testutil.FailErr(t, "freshAdapter.LookupExportOutcome late failure", err)
	if !ok2 || exp2.Succeeded || exp2.ErrorCode != "SCRATCH_EXPORT_QUOTA_EXCEEDED" || exp2.ResponseBody != lateFailBody {
		t.Fatalf("first terminal failure was overwritten: ok=%v exp=%+v", ok2, exp2)
	}
}
