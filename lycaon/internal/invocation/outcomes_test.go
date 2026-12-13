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

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func allowOutcomeAuth(context.Context, invocation.OutcomeTuple) error { return nil }

func seedAssistantToolCall(t *testing.T, database db.ReadHandle, sessionID, msgID, toolCallID, toolName string, _ int, args map[string]any) {
	t.Helper()
	st := store.NewSQL(database)
	testutil.FailErr(t, "append assistant message "+msgID, st.Transcript.AppendMessages(t.Context(), sessionID, api.Message{
		ID:        msgID,
		Role:      api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: toolCallID, Name: toolName, Args: args}},
	}))
}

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
	seedAssistantToolCall(t, db, "s1", "asst-1", "call-1", "recall", 1, args)
	r1, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-1", ToolCallID: "call-1", ToolName: "recall", Args: args, Contract: contract,
	})
	testutil.FailErr(t, "begin r1", err)
	seedAssistantToolCall(t, db, "s1", "asst-2", "call-2", "recall", 2, args)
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
	heldArgs := map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": "pty-h"}}}
	seedAssistantToolCall(t, db, "s1", "asst-h", "call-h", "recall", 3, heldArgs)
	rHeld, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-h", ToolCallID: "call-h", ToolName: "recall", Args: heldArgs, Contract: contract,
	})
	testutil.FailErr(t, "begin rHeld", err)
	tupleHeld := invocation.OutcomeTuple{
		ReceiptID: rHeld.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-h", ToolCallID: "call-h", ToolName: "recall", ViewName: "terminal.output", ArgsDigest: rHeld.ArgsDigest,
	}
	// Missing target handle must be rejected on MarkHeldPending for output views.
	if err := store.MarkHeldPending(ctx, tupleHeld, "held-1"); err == nil {
		t.Fatal("expected MarkHeldPending without TargetHandle to fail for output view")
	}
	tupleHeld.TargetHandle = "pty-h"
	testutil.FailErr(t, "MarkHeldPending", store.MarkHeldPending(ctx, tupleHeld, "held-1"))
	// Pending lookup preserves TargetHandle on LookupHeldTuple.
	pendingTuple, err := freshStore.LookupHeldTuple(ctx, "s1", testdbseed.DefaultProjectID, "held-1")
	testutil.FailErr(t, "LookupHeldTuple pending", err)
	if pendingTuple.TargetHandle != "pty-h" {
		t.Fatalf("pending TargetHandle = %q, want pty-h", pendingTuple.TargetHandle)
	}
	if _, err := freshStore.LoadByHeldHandle(ctx, "s1", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomePending) {
		t.Fatalf("expected ErrOutcomePending while held call is pending, got %v", err)
	}
	heldBody := []byte(`{"record":{"view":"terminal.output","data":{"text":"READY"}}}`)
	testutil.FailErr(t, "CompleteHeldOutcome", store.CompleteHeldOutcome(ctx, invocation.OutcomeRecord{
		Tuple: tupleHeld, HeldHandle: "held-1", Outcome: api.ToolResultOutcomeCompleted,
		AttributionJSON: `{"view":"terminal.output","target_handle":"pty-h"}`,
	}, heldBody))
	// LookupByOccurrence with mismatched TargetHandle fails closed AND preserves receipt.
	_, recMismatch, err := freshStore.LookupByOccurrence(ctx, invocation.OccurrenceKey{
		SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, AssistantMessageID: "asst-h",
		ToolCallID: "call-h", ToolName: "recall", ViewName: "terminal.output", ArgsDigest: rHeld.ArgsDigest,
		TargetHandle: "pty-other",
	}, allowOutcomeAuth)
	if !errors.Is(err, invocation.ErrOutcomeUnavailable) || recMismatch == nil || recMismatch.ID != rHeld.ID {
		t.Fatalf("mismatched target occurrence lookup = (rec=%+v, err=%v), want ErrOutcomeUnavailable + preserved receipt", recMismatch, err)
	}
	// LookupByOccurrence on revoked auth preserves existing receipt AND receives trusted target.
	var seenTarget string
	_, recDenied, err := freshStore.LookupByOccurrence(ctx, invocation.OccurrenceKey{
		SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, AssistantMessageID: "asst-h",
		ToolCallID: "call-h", ToolName: "recall", ViewName: "terminal.output", ArgsDigest: rHeld.ArgsDigest,
		TargetHandle: "pty-h",
	}, func(_ context.Context, got invocation.OutcomeTuple) error {
		seenTarget = got.TargetHandle
		return errors.New("denied")
	})
	if !errors.Is(err, invocation.ErrOutcomeUnauthorized) || recDenied == nil || recDenied.ID != rHeld.ID || seenTarget != "pty-h" {
		t.Fatalf("revoked occurrence lookup = (rec=%+v, target=%q, err=%v), want ErrOutcomeUnauthorized + receipt + target=pty-h", recDenied, seenTarget, err)
	}
	// Cross-session lookup for held handle must fail not found / unauthorized.
	if _, err := freshStore.LoadByHeldHandle(ctx, "s2", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeNotFound) {
		t.Fatalf("cross-session held handle lookup = %v, want ErrOutcomeNotFound", err)
	}
	gotHeld, err := freshStore.LoadByHeldHandle(ctx, "s1", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth)
	testutil.FailErr(t, "LoadByHeldHandle settled", err)
	if string(gotHeld.Body) != string(heldBody) {
		t.Fatalf("held body = %q, want %q", gotHeld.Body, heldBody)
	}
	// Monotonic held_state: a late MarkHeldPending after settlement must NEVER overwrite settled blob or state.
	testutil.FailErr(t, "late MarkHeldPending after settlement", store.MarkHeldPending(ctx, tupleHeld, "held-1"))
	gotHeldAfterLatePending, err := freshStore.LoadByHeldHandle(ctx, "s1", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth)
	testutil.FailErr(t, "LoadByHeldHandle after late pending", err)
	if string(gotHeldAfterLatePending.Body) != string(heldBody) {
		t.Fatalf("late pending overwrote settled held body: got=%q want=%q", gotHeldAfterLatePending.Body, heldBody)
	}
	// Real SQL tamper test on post-restart durable held lookup: mutating ONLY
	// attribution_json to another valid same-view target handle must fail closed.
	_, err = db.ExecContext(ctx, `UPDATE invocation_outcomes SET attribution_json = '{"view":"terminal.output","target_handle":"pty-tampered"}' WHERE receipt_id = ?`, rHeld.ID)
	testutil.FailErr(t, "tamper held attribution_json", err)
	if _, err := freshStore.LoadByHeldHandle(ctx, "s1", testdbseed.DefaultProjectID, "held-1", allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeUnavailable) {
		t.Fatalf("tampered same-view held attribution must fail closed with ErrOutcomeUnavailable, got %v", err)
	}
	// Restore valid held attribution for remaining checks.
	_, err = db.ExecContext(ctx, `UPDATE invocation_outcomes SET attribution_json = '{"view":"terminal.output","target_handle":"pty-h"}' WHERE receipt_id = ?`, rHeld.ID)
	testutil.FailErr(t, "restore held attribution_json", err)

	assertExportContractAndBlobIntegrity(t, ctx, dataDir, store, freshStore, tuple1, tuple2, body1, body2, got1.BlobSHA256)
}

func assertExportContractAndBlobIntegrity(
	t *testing.T,
	ctx context.Context,
	dataDir string,
	store, freshStore *invocation.OutcomeStore,
	tuple1, tuple2 invocation.OutcomeTuple,
	body1, body2 []byte,
	blob1SHA string,
) {
	t.Helper()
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
	blobPath := filepath.Join(project.HostDataDir(dataDir, testdbseed.DefaultProjectID), "invocation_outcomes", blob1SHA[:2], blob1SHA+".bin")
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
	concArgs := map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": "p1"}}}
	seedAssistantToolCall(t, db, "s1", "asst-c", "call-c", "recall", 1, concArgs)
	rConc, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-c", ToolCallID: "call-c", ToolName: "recall",
		Args: concArgs, Contract: contract,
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
	failArgs := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "hf", "cursor": "0"}}}
	seedAssistantToolCall(t, db, "s1", "asst-f", "call-f", "recall", 2, failArgs)
	rFail, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-f", ToolCallID: "call-f", ToolName: "recall",
		Args: failArgs, Contract: contract,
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
		pArgs := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": name, "cursor": "0"}}}
		seedAssistantToolCall(t, db, "s1", "asst-"+name, name, "recall", 10+i, pArgs)
		r, bErr := recorder.Begin(ctx, invocation.Start{
			ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
			AssistantMessageID: "asst-" + name, ToolCallID: name, ToolName: "recall",
			Args: pArgs, Contract: contract,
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

func TestOutcomeStoreInterleavedSameDigestPublicationCleanupRollbackAndRecoveryAuth(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db := testdbfixture.OpenPath(t, filepath.Join(dataDir, "outcomes-race.db"))
	testdbseed.InsertSession(t, db, "s1", testdbseed.DefaultProjectID)

	recorder := invocation.NewSQLRecorder(db)
	store := invocation.NewOutcomeStore(db, dataDir)
	contract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract not declared")
	}

	sameBody := []byte(`{"record":{"view":"job.output","data":{"chunks":["shared-digest-body"]}}}`)

	// Seed and delete an initial row with the same digest so the blob exists with 0 refs.
	r0Args := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "h0", "cursor": "0"}}}
	seedAssistantToolCall(t, db, "s1", "asst-0", "call-0", "recall", 1, r0Args)
	r0, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-0", ToolCallID: "call-0", ToolName: "recall",
		Args: r0Args, Contract: contract,
	})
	testutil.FailErr(t, "begin r0", err)
	tuple0 := invocation.OutcomeTuple{
		ReceiptID: r0.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-0", ToolCallID: "call-0", ToolName: "recall", ViewName: "job.output", ArgsDigest: r0.ArgsDigest,
	}
	_, err = store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-0",
	}, invocation.OutcomeRecord{Tuple: tuple0, Outcome: api.ToolResultOutcomeCompleted}, sameBody)
	testutil.FailErr(t, "settle r0", err)
	_, err = db.ExecContext(ctx, `DELETE FROM invocation_outcomes WHERE receipt_id = ?`, r0.ID)
	testutil.FailErr(t, "delete outcome r0", err)

	// Interleave same-digest publication (paused before commit) with CleanupOrphanBlobs.
	r1Args := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "h1", "cursor": "0"}}}
	seedAssistantToolCall(t, db, "s1", "asst-1", "call-1", "recall", 2, r1Args)
	r1, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-1", ToolCallID: "call-1", ToolName: "recall",
		Args: r1Args, Contract: contract,
	})
	testutil.FailErr(t, "begin r1", err)
	tuple1 := invocation.OutcomeTuple{
		ReceiptID: r1.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-1", ToolCallID: "call-1", ToolName: "recall", ViewName: "job.output", ArgsDigest: r1.ArgsDigest,
	}

	atCommit := make(chan struct{})
	allowCommit := make(chan struct{})
	store.SetBeforeCommitHook(func() {
		close(atCommit)
		<-allowCommit
	})

	pubDone := make(chan error, 1)
	go func() {
		_, pubErr := store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
			Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-1",
		}, invocation.OutcomeRecord{
			Tuple:           tuple1,
			Outcome:         api.ToolResultOutcomeCompleted,
			AttributionJSON: `{"view":"job.output","target_handle":"h1"}`,
		}, sameBody)
		pubDone <- pubErr
	}()

	<-atCommit
	cleanupDone := make(chan int, 1)
	go func() {
		n, cErr := store.CleanupOrphanBlobs(ctx, testdbseed.DefaultProjectID)
		if cErr != nil {
			t.Errorf("CleanupOrphanBlobs: %v", cErr)
		}
		cleanupDone <- n
	}()

	// Allow commit to complete; CleanupOrphanBlobs must serialize after commit and NOT delete the blob.
	close(allowCommit)
	testutil.FailErr(t, "interleaved SettleWithOutcome", <-pubDone)
	store.SetBeforeCommitHook(nil)
	if removed := <-cleanupDone; removed != 0 {
		t.Fatalf("CleanupOrphanBlobs deleted newly committed same-digest blob: removed=%d", removed)
	}
	loaded, err := store.LoadByTuple(ctx, tuple1, allowOutcomeAuth)
	testutil.FailErr(t, "LoadByTuple after interleaved cleanup", err)
	if string(loaded.Body) != string(sameBody) {
		t.Fatalf("loaded body = %q, want %q", loaded.Body, sameBody)
	}

	// Rollback case: settling already-settled r1 writes a unique blob then rolls back -> CleanupOrphanBlobs reclaims it.
	rollbackBody := []byte(`{"record":{"view":"job.output","data":{"chunks":["rollback-only"]}}}`)
	if _, err := store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-dup",
	}, invocation.OutcomeRecord{Tuple: tuple1, Outcome: api.ToolResultOutcomeCompleted}, rollbackBody); err == nil {
		t.Fatal("expected duplicate settlement to fail and roll back")
	}
	removed, err := store.CleanupOrphanBlobs(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "CleanupOrphanBlobs after rollback", err)
	if removed != 1 {
		t.Fatalf("expected 1 rolled-back orphan blob reclaimed, got %d", removed)
	}

	// Real SQL recovery path: list unanswered bound outcomes through the actual
	// SQL query, verify valid target recovers, then tamper ONLY attribution_json
	// to another valid same-view handle and verify recovery refuses delivery.
	pending, err := store.ListCompletedBoundWithoutResult(ctx, "s1")
	testutil.FailErr(t, "ListCompletedBoundWithoutResult valid", err)
	if len(pending) != 1 {
		t.Fatalf("pending completed bound outcomes = %d, want 1", len(pending))
	}
	recovered, err := store.LoadUnansweredBody(ctx, pending[0], allowOutcomeAuth)
	testutil.FailErr(t, "LoadUnansweredBody valid SQL path", err)
	if string(recovered.Body) != string(sameBody) || recovered.Record.Tuple.TargetHandle != "h1" {
		t.Fatalf("unexpected valid recovery: target=%q body=%q", recovered.Record.Tuple.TargetHandle, recovered.Body)
	}
	// Revoked authority on real SQL item fails closed with ErrOutcomeUnauthorized.
	revokeAuth := func(context.Context, invocation.OutcomeTuple) error { return errors.New("reach revoked") }
	if _, err := store.LoadUnansweredBody(ctx, pending[0], revokeAuth); !errors.Is(err, invocation.ErrOutcomeUnauthorized) {
		t.Fatalf("revoked recovery auth = %v, want ErrOutcomeUnauthorized", err)
	}
	// Tamper ONLY attribution_json in SQLite to another valid same-view handle (h-other)
	// while leaving the original assistant tool call (h1) and receipt unchanged.
	_, err = db.ExecContext(ctx, `UPDATE invocation_outcomes SET attribution_json = '{"view":"job.output","target_handle":"h-other"}' WHERE receipt_id = ?`, r1.ID)
	testutil.FailErr(t, "tamper recovery attribution_json", err)
	tamperedPending, err := store.ListCompletedBoundWithoutResult(ctx, "s1")
	testutil.FailErr(t, "ListCompletedBoundWithoutResult tampered", err)
	if len(tamperedPending) != 1 {
		t.Fatalf("tampered pending = %d, want 1", len(tamperedPending))
	}
	if _, err := store.LoadUnansweredBody(ctx, tamperedPending[0], allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeUnavailable) {
		t.Fatalf("same-view replacement target in attribution_json must fail closed with ErrOutcomeUnavailable, got %v", err)
	}
	// Malformed attribution_json in SQLite also fails closed.
	_, err = db.ExecContext(ctx, `UPDATE invocation_outcomes SET attribution_json = '{bad-json' WHERE receipt_id = ?`, r1.ID)
	testutil.FailErr(t, "malform recovery attribution_json", err)
	malformedPending, err := store.ListCompletedBoundWithoutResult(ctx, "s1")
	testutil.FailErr(t, "ListCompletedBoundWithoutResult malformed", err)
	if len(malformedPending) != 1 {
		t.Fatalf("malformed pending = %d, want 1", len(malformedPending))
	}
	if _, err := store.LoadUnansweredBody(ctx, malformedPending[0], allowOutcomeAuth); !errors.Is(err, invocation.ErrOutcomeUnavailable) {
		t.Fatalf("malformed SQL attribution_json = %v, want ErrOutcomeUnavailable", err)
	}

	assertIntermediateSymlinkRefusal(t, ctx, db, dataDir, recorder, store, contract)
}

func assertIntermediateSymlinkRefusal(
	t *testing.T,
	ctx context.Context,
	database db.ReadHandle,
	dataDir string,
	recorder *invocation.SQLRecorder,
	store *invocation.OutcomeStore,
	contract toolcontract.Contract,
) {
	t.Helper()
	// Intermediate symlink refusal: replace invocation_outcomes/<prefix> with a
	// symlink to an outside directory; SettleWithOutcome must fail closed with
	// ErrOutcomeUnavailable and write ZERO files into the outside directory.
	outsideDir := t.TempDir()
	symBody := []byte(`{"record":{"view":"job.output","data":{"chunks":["symlink-probe"]}}}`)
	symSum := sha256.Sum256(symBody)
	symPrefix := hex.EncodeToString(symSum[:])[:2]
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "EnsureHostDataDir", err)
	prefixPath := filepath.Join(hostDir, "invocation_outcomes", symPrefix)
	_ = os.RemoveAll(prefixPath)
	testutil.FailErr(t, "create intermediate symlink", os.Symlink(outsideDir, prefixPath))

	symArgs := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "h-sym", "cursor": "0"}}}
	seedAssistantToolCall(t, database, "s1", "asst-sym", "call-sym", "recall", 3, symArgs)
	rSym, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-sym", ToolCallID: "call-sym", ToolName: "recall",
		Args: symArgs, Contract: contract,
	})
	testutil.FailErr(t, "begin rSym", err)
	_, err = store.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: string(contract.Evidence()), EvidenceRef: "msg-sym",
	}, invocation.OutcomeRecord{
		Tuple: invocation.OutcomeTuple{
			ReceiptID: rSym.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
			AssistantMessageID: "asst-sym", ToolCallID: "call-sym", ToolName: "recall", ViewName: "job.output", ArgsDigest: rSym.ArgsDigest,
		},
		Outcome:         api.ToolResultOutcomeCompleted,
		AttributionJSON: `{"view":"job.output","target_handle":"h-sym"}`,
	}, symBody)
	if !errors.Is(err, invocation.ErrOutcomeUnavailable) {
		t.Fatalf("intermediate symlink publication = %v, want ErrOutcomeUnavailable", err)
	}
	entries, err := os.ReadDir(outsideDir)
	testutil.FailErr(t, "ReadDir outsideDir", err)
	if len(entries) != 0 {
		t.Fatalf("intermediate symlink leaked %d files into outsideDir", len(entries))
	}
}
