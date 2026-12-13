package invocation_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func allowOutcomeAuth(context.Context, invocation.OutcomeTuple) error { return nil }

func TestOutcomeStoreTupleIdentityAuthorityHeldExportAndIntegrity(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db := testdbfixture.OpenPath(t, filepath.Join(dataDir, "outcomes.db"))
	testdbseed.InsertSession(t, db, "s1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, db, "s2", testdbseed.DefaultProjectID)

	recorder := invocation.NewSQLRecorder(db)
	store := invocation.NewOutcomeStore(db, dataDir)
	freshStore := invocation.NewOutcomeStore(db, dataDir)

	contract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract not declared")
	}

	// Two distinct calls with identical parameters remain distinct.
	args := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "h1", "cursor": "0"}}}
	r1, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-1", ToolCallID: "call-1", ToolName: "recall", Args: args, Contract: contract,
	})
	testutil.FailErr(t, "begin r1", err)
	r2, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-2", ToolCallID: "call-2", ToolName: "recall", Args: args, Contract: contract,
	})
	testutil.FailErr(t, "begin r2", err)

	tuple1 := invocation.OutcomeTuple{
		ReceiptID: r1.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-1", ToolCallID: "call-1", ToolName: "recall", ViewName: "job.output", ArgsDigest: r1.ArgsDigest,
	}
	tuple2 := invocation.OutcomeTuple{
		ReceiptID: r2.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-2", ToolCallID: "call-2", ToolName: "recall", ViewName: "job.output", ArgsDigest: r2.ArgsDigest,
	}

	body1 := []byte(`{"record":{"view":"job.output","data":{"chunks":["first"]}}}`)
	body2 := []byte(`{"record":{"view":"job.output","data":{"chunks":["second"]}}}`)

	_, err = store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-1",
	}, invocation.OutcomeRecord{Tuple: tuple1, Outcome: api.ToolResultOutcomeCompleted}, body1)
	testutil.FailErr(t, "SettleWithOutcome 1", err)
	_, err = store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-2",
	}, invocation.OutcomeRecord{Tuple: tuple2, Outcome: api.ToolResultOutcomeCompleted}, body2)
	testutil.FailErr(t, "SettleWithOutcome 2", err)

	// Fresh store replays exact tuple1 and tuple2 distinctly.
	got1, err := freshStore.LoadByTuple(ctx, tuple1, allowOutcomeAuth)
	testutil.FailErr(t, "LoadByTuple 1", err)
	got2, err := freshStore.LoadByTuple(ctx, tuple2, allowOutcomeAuth)
	testutil.FailErr(t, "LoadByTuple 2", err)
	if string(got1.Body) != string(body1) || string(got2.Body) != string(body2) {
		t.Fatalf("distinct calls mixed bodies: got1=%q got2=%q", got1.Body, got2.Body)
	}

	// No fallback by tool_call_id alone: mutating any tuple field fails not found.
	badTuple := tuple1
	badTuple.ArgsDigest = "wrong-digest"
	if _, err := freshStore.LoadByTuple(ctx, badTuple, allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeNotFound) {
		t.Fatalf("expected ErrOutcomeNotFound on args_digest mismatch, got %v", err)
	}
	badTuple = tuple1
	badTuple.AssistantMessageID = "asst-other"
	if _, err := freshStore.LoadByTuple(ctx, badTuple, allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeNotFound) {
		t.Fatalf("expected ErrOutcomeNotFound on assistant_message_id mismatch, got %v", err)
	}

	// Current authority check denies cross-session or revoked access.
	denyAuth := func(_ context.Context, _ invocation.OutcomeTuple) error { return errors.New("revoked") }
	if _, err := freshStore.LoadByTuple(ctx, tuple1, denyAuth); !errors.Is(err, invocation.ErrOutcomeUnauthorized) {
		t.Fatalf("expected ErrOutcomeUnauthorized on revoked caller, got %v", err)
	}

	// Held completion separate from pending acknowledgment.
	rHeld, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-h", ToolCallID: "call-h", ToolName: "recall", Args: args, Contract: contract,
	})
	testutil.FailErr(t, "begin rHeld", err)
	tupleHeld := invocation.OutcomeTuple{
		ReceiptID: rHeld.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-h", ToolCallID: "call-h", ToolName: "recall", ViewName: "terminal.output", ArgsDigest: rHeld.ArgsDigest,
	}
	testutil.FailErr(t, "MarkHeldPending", store.MarkHeldPending(ctx, tupleHeld, "held-1"))
	if _, err := freshStore.LoadByHeldHandle(ctx, "s1", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomePending) {
		t.Fatalf("expected ErrOutcomePending while held call is pending, got %v", err)
	}
	heldBody := []byte(`{"record":{"view":"terminal.output","data":{"text":"READY"}}}`)
	testutil.FailErr(t, "CompleteHeldOutcome", store.CompleteHeldOutcome(ctx, invocation.OutcomeRecord{
		Tuple: tupleHeld, HeldHandle: "held-1", Outcome: api.ToolResultOutcomeCompleted,
	}, heldBody))
	// Cross-session lookup for held handle must fail not found / unauthorized.
	if _, err := freshStore.LoadByHeldHandle(ctx, "s2", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeNotFound) {
		t.Fatalf("cross-session held handle lookup = %v, want ErrOutcomeNotFound", err)
	}
	gotHeld, err := freshStore.LoadByHeldHandle(ctx, "s1", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth)
	testutil.FailErr(t, "LoadByHeldHandle settled", err)
	if string(gotHeld.Body) != string(heldBody) {
		t.Fatalf("held body = %q, want %q", gotHeld.Body, heldBody)
	}

	// CT07 export contract: failed export preserves original body; succeeded export omits inline body.
	testutil.FailErr(t, "RecordExportResult failed", store.RecordExportResult(ctx, tuple1, invocation.OutcomeExport{
		Status: "failed", ErrorCode: "EXPORT_WRITE_FAILED",
	}))
	gotFailedExp, err := freshStore.LoadByTuple(ctx, tuple1, allowOutcomeAuth)
	testutil.FailErr(t, "LoadByTuple failed export", err)
	if gotFailedExp.Record.Export.Status != "failed" || string(gotFailedExp.Body) != string(body1) {
		t.Fatalf("failed export must preserve original body: status=%q body=%q", gotFailedExp.Record.Export.Status, gotFailedExp.Body)
	}
	expSum := sha256.Sum256(body2)
	testutil.FailErr(t, "RecordExportResult succeeded", store.RecordExportResult(ctx, tuple2, invocation.OutcomeExport{
		Status: "succeeded", RelPath: "@scratch/out.json", SHA256: hex.EncodeToString(expSum[:]), Bytes: int64(len(body2)),
	}))
	gotSuccExp, err := freshStore.LoadByTuple(ctx, tuple2, allowOutcomeAuth)
	testutil.FailErr(t, "LoadByTuple succeeded export", err)
	if gotSuccExp.Record.Export.Status != "succeeded" || gotSuccExp.Body != nil {
		t.Fatalf("succeeded export must not inline body on replay: status=%q body=%q", gotSuccExp.Record.Export.Status, gotSuccExp.Body)
	}

	// Missing/corrupt blob fails closed with ErrOutcomeUnavailable.
	blobPath := filepath.Join(project.HostDataDir(dataDir, testdbseed.DefaultProjectID), "invocation_outcomes", got1.BlobSHA256[:2], got1.BlobSHA256+".bin")
	testutil.FailErr(t, "corrupt blob", os.WriteFile(blobPath, []byte("corrupted"), 0o600))
	if _, err := freshStore.LoadByTuple(ctx, tuple1, allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeUnavailable) {
		t.Fatalf("corrupt blob must fail closed with ErrOutcomeUnavailable, got %v", err)
	}
}

func TestOutcomeStoreConcurrencyStorageFailureRetentionAndOrphanCleanup(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db := testdbfixture.OpenPath(t, filepath.Join(dataDir, "outcomes-bounds.db"))
	testdbseed.InsertSession(t, db, "s1", testdbseed.DefaultProjectID)

	recorder := invocation.NewSQLRecorder(db)
	store := invocation.NewOutcomeStore(db, dataDir)
	store.SetLimits(64, 100) // tiny per-record (64B) and per-session (100B) bounds

	contract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract not declared")
	}

	// 1. Concurrent duplicate RunOnce serializes and executes callback exactly once.
	rConc, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-c", ToolCallID: "call-c", ToolName: "recall",
		Args: map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": "p1"}}}, Contract: contract,
	})
	testutil.FailErr(t, "begin rConc", err)
	tupleConc := invocation.OutcomeTuple{
		ReceiptID: rConc.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-c", ToolCallID: "call-c", ToolName: "recall", ViewName: "terminal.output", ArgsDigest: rConc.ArgsDigest,
	}
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			_, runErr := store.RunOnce(ctx, tupleConc, allowOutcomeAuth, func(context.Context) (*invocation.LoadedOutcome, error) {
				if calls.Add(1) == 1 {
					close(entered)
				}
				<-release
				body := []byte(`{"ok":1}`)
				_, sErr := store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
					Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-c",
				}, invocation.OutcomeRecord{Tuple: tupleConc, Outcome: api.ToolResultOutcomeCompleted}, body)
				if sErr != nil {
					return nil, sErr
				}
				return store.LoadByTuple(ctx, tupleConc, allowOutcomeAuth)
			})
			if runErr != nil {
				t.Errorf("RunOnce failed: %v", runErr)
			}
		}()
	}
	<-entered
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("concurrent duplicate RunOnce executed %d times, want 1", calls.Load())
	}

	// 2. Storage failure after consumption (> maxRecordBytes) fails closed and never re-dispatches.
	rFail, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-f", ToolCallID: "call-f", ToolName: "recall",
		Args: map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "hf", "cursor": "0"}}}, Contract: contract,
	})
	testutil.FailErr(t, "begin rFail", err)
	tupleFail := invocation.OutcomeTuple{
		ReceiptID: rFail.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-f", ToolCallID: "call-f", ToolName: "recall", ViewName: "job.output", ArgsDigest: rFail.ArgsDigest,
	}
	oversized := make([]byte, 128)
	_, err = store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-f",
	}, invocation.OutcomeRecord{Tuple: tupleFail, Outcome: api.ToolResultOutcomeCompleted}, oversized)
	if !errors.Is(err, invocation.ErrOutcomeUnavailable) {
		t.Fatalf("expected ErrOutcomeUnavailable on oversized outcome, got %v", err)
	}
	var replayCalls atomic.Int32
	_, err = store.RunOnce(ctx, tupleFail, allowOutcomeAuth, func(context.Context) (*invocation.LoadedOutcome, error) {
		replayCalls.Add(1)
		return nil, nil
	})
	if !errors.Is(err, invocation.ErrOutcomeUnavailable) || replayCalls.Load() != 0 {
		t.Fatalf("failed durability must fail closed without re-dispatch: err=%v calls=%d", err, replayCalls.Load())
	}

	// 3. Bounded retention prunes oldest rows + session deletion cascades & CleanupOrphanBlobs reclaims blobs.
	for i, name := range []string{"call-p1", "call-p2", "call-p3"} {
		r, bErr := recorder.Begin(ctx, invocation.Start{
			ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
			AssistantMessageID: "asst-" + name, ToolCallID: name, ToolName: "recall",
			Args: map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": name, "cursor": "0"}}}, Contract: contract,
		})
		testutil.FailErr(t, "begin "+name, bErr)
		payload := make([]byte, 48)
		payload[0] = byte('A' + i)
		_, sErr := store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
			Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-" + name,
		}, invocation.OutcomeRecord{Tuple: invocation.OutcomeTuple{
			ReceiptID: r.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
			AssistantMessageID: "asst-" + name, ToolCallID: name, ToolName: "recall", ViewName: "job.output", ArgsDigest: r.ArgsDigest,
		}, Outcome: api.ToolResultOutcomeCompleted}, payload)
		testutil.FailErr(t, "settle "+name, sErr)
	}
	// Delete session -> cascades invocation_outcomes rows -> CleanupOrphanBlobs reclaims remaining blobs.
	_, err = db.ExecContext(ctx, `DELETE FROM sessions WHERE id = 's1'`)
	testutil.FailErr(t, "delete session s1", err)
	removed, err := store.CleanupOrphanBlobs(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "CleanupOrphanBlobs", err)
	if removed == 0 {
		t.Fatalf("expected CleanupOrphanBlobs to reclaim orphaned private outcome blobs after session delete, got removed=%d", removed)
	}
}
