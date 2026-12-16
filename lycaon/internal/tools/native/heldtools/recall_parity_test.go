package heldtools

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHeldCallRealDomainSideBySideParity(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "held.db"))
	testdbseed.InsertSessionWithRoot(t, sqlDB, "s1", testdbseed.DefaultProjectID, dir)
	testdbseed.InsertSession(t, sqlDB, "s2", testdbseed.DefaultProjectID)

	heldReg := heldcall.New(nil, nil)
	release := make(chan struct{})
	handle := holdCall(t, heldReg, func(ctx context.Context) heldcall.Settled {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return heldcall.Settled{
			Content: `{"results":["a.go","b.go"]}`,
			Outcome: api.ToolResultOutcomeCompleted,
		}
	})

	legacy := &ResultTool{Registry: heldReg}
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind held.call", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		HeldCall: legacy.Run,
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	toolReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(toolReg, svc))

	s1Ctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"held.call": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}

	assertParity := func(label string, args map[string]any) map[string]any {
		t.Helper()
		legacyRaw, err := legacy.Run(t.Context(), args, s1Ctx)
		testutil.FailErr(t, "legacy "+label, err)
		var legacyMap map[string]any
		testutil.FailErr(t, "decode legacy "+label, json.Unmarshal([]byte(legacyRaw), &legacyMap))

		recRaw, err := toolReg.Run(t.Context(), recall.ToolName, map[string]any{
			"record": map[string]any{"view": "held.call", "params": args},
		}, s1Ctx)
		testutil.FailErr(t, "recall "+label, err)
		var recRes recall.Result
		testutil.FailErr(t, "decode recall "+label, json.Unmarshal([]byte(recRaw), &recRes))

		got, ok := recRes.Record.Data.(map[string]any)
		if !ok {
			t.Fatalf("%s: unexpected record data %T", label, recRes.Record.Data)
		}
		// Compare all deterministic fields (elapsed_ms may tick by 1ms between calls).
		delete(legacyMap, "elapsed_ms")
		delete(got, "elapsed_ms")
		if !reflect.DeepEqual(got, legacyMap) {
			t.Fatalf("%s parity mismatch:\nrecall=%#v\nlegacy=%#v", label, got, legacyMap)
		}
		return got
	}

	// 1. Running state parity (stopped omits false via omitempty).
	running := assertParity("running", map[string]any{"handle": handle})
	if running["state"] != "running" || running["stopped"] == true {
		t.Fatalf("unexpected running payload: %#v", running)
	}

	// 2. Stopped-while-running state parity.
	_, err := heldReg.Stop("s1", handle)
	testutil.FailErr(t, "stop held call", err)
	close(release)

	// 3. Settled state parity with original outcome and embedded JSON result.
	settled := assertParity("settled", map[string]any{"handle": handle, "wait_ms": 2000})
	if settled["state"] != "settled" || settled["outcome"] != "completed" || settled["stopped"] != true {
		t.Fatalf("unexpected settled payload: %#v", settled)
	}

	// 4. Cross-session isolation parity: s2 cannot read s1's exact held handle.
	s2Ctx := s1Ctx
	s2Ctx.Identity.SessionID = "s2"
	_, legacyErr := legacy.Run(t.Context(), map[string]any{"handle": handle}, s2Ctx)
	_, recallErr := toolReg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": handle}},
	}, s2Ctx)
	var lRej, rRej *toolrejection.ToolReject
	if !errors.As(legacyErr, &lRej) || !errors.As(recallErr, &rRej) || lRej.Code != rRej.Code {
		t.Fatalf("cross-session reject mismatch: legacy=%v recall=%v", legacyErr, recallErr)
	}

	// 5. Denied held.call remains denied via help and guessed handle.
	deniedCtx := s1Ctx
	deniedCtx.Turn.TurnOfferedToolNames = []string{"recall"}
	deniedCtx.Turn.RecallViewGrants = nil
	helpOut, err := toolReg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help"},
	}, deniedCtx)
	testutil.FailErr(t, "denied help", err)
	if strings.Contains(helpOut, `"held.call"`) {
		t.Fatalf("denied held.call leaked into help: %s", helpOut)
	}
	_, err = toolReg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": handle}},
	}, deniedCtx)
	if !errors.As(err, &rRej) || rRej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED for denied held.call, got %v", err)
	}
}

func TestHeldResultDurableFallbackAndLiveAuthorizationParity(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "held-durable.db"))
	testdbseed.InsertSessionWithRoot(t, sqlDB, "s1", testdbseed.DefaultProjectID, dir)

	recorder := invocation.NewSQLRecorder(sqlDB)
	outcomes := invocation.NewOutcomeStore(sqlDB, dir)
	contract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract missing")
	}
	args := map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": "pty-1"}}}
	st := store.NewSQL(sqlDB)
	testutil.FailErr(t, "append assistant tool call", st.Transcript.AppendMessages(ctx, "s1", api.Message{
		ID: "asst-1", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-1", Name: "recall", Args: args}},
	}))
	rec, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1",
		AssistantMessageID: "asst-1", ToolCallID: "call-1", ToolName: "recall", Args: args, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)

	heldReg := heldcall.New(nil, nil)
	release := make(chan struct{})
	out, err := heldReg.Run(ctx, heldcall.Spec{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1", ToolCallID: "call-1",
		Tool: "recall", ProtectedView: "terminal.output", TargetHandle: "pty-1",
		ArgsDigest: rec.ArgsDigest, Budget: 1,
	}, func(runCtx context.Context) heldcall.Settled {
		select {
		case <-release:
		case <-runCtx.Done():
		}
		return heldcall.Settled{Content: `{"record":{"view":"terminal.output","data":{"text":"LIVE_AND_DURABLE"}}}`, Outcome: api.ToolResultOutcomeCompleted}
	})
	testutil.FailErr(t, "hold protected recall call", err)
	handle := out.Handle
	tuple := invocation.OutcomeTuple{
		ReceiptID: rec.ID, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-1", ToolCallID: "call-1", ToolName: "recall", ViewName: "terminal.output", ArgsDigest: rec.ArgsDigest,
		TargetHandle: "pty-1",
	}
	testutil.FailErr(t, "MarkHeldPending", outcomes.MarkHeldPending(ctx, tuple, handle))
	close(release)
	testutil.FailErr(t, "CompleteHeldOutcome", outcomes.CompleteHeldOutcome(ctx, invocation.OutcomeRecord{
		Tuple: tuple, HeldHandle: handle, Outcome: api.ToolResultOutcomeCompleted,
		AttributionJSON: `{"view":"terminal.output","target_handle":"pty-1"}`,
	}, []byte(`{"record":{"view":"terminal.output","data":{"text":"LIVE_AND_DURABLE"}}}`)))

	authorized := true
	auth := func(_ context.Context, got invocation.OutcomeTuple) error {
		if !authorized || got.SessionID != "s1" || got.ProjectID != testdbseed.DefaultProjectID || got.TargetHandle != "pty-1" {
			return invocation.ErrOutcomeUnauthorized
		}
		return nil
	}
	s1Ctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"held.call": true, "terminal.output": true},
		},
	}

	// Verify retired standalone held_result is NOT registered on live registries.
	liveReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterWithOutcomes live", RegisterWithOutcomes(liveReg, heldReg, outcomes, auth))
	if _, ok := liveReg.Definition("held_result"); ok {
		t.Fatal("retired standalone held_result must not be registered on live registry")
	}

	// 1. Live ResultTool domain reader succeeds when authorized and fails closed when revoked.
	liveTool := &ResultTool{Registry: heldReg, Outcomes: outcomes, OutcomeAuth: auth}
	liveRaw, err := liveTool.Run(ctx, map[string]any{"handle": handle, "wait_ms": 2000}, s1Ctx)
	testutil.FailErr(t, "live authorized held.call reader", err)
	if !strings.Contains(liveRaw, "LIVE_AND_DURABLE") {
		t.Fatalf("unexpected live held.call result: %s", liveRaw)
	}
	authorized = false
	_, err = liveTool.Run(ctx, map[string]any{"handle": handle}, s1Ctx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_RECORD_FORBIDDEN" {
		t.Fatalf("live held.call reader must enforce current view authorization when revoked, got %v", err)
	}

	// 2. Post-restart empty heldcall.Registry falls back to durable OutcomeStore with same auth.
	freshHeld := heldcall.New(nil, nil)
	freshOutcomes := invocation.NewOutcomeStore(sqlDB, dir)
	restartTool := &ResultTool{Registry: freshHeld, Outcomes: freshOutcomes, OutcomeAuth: auth}
	_, err = restartTool.Run(ctx, map[string]any{"handle": handle}, s1Ctx)
	if !errors.As(err, &rej) || rej.Code != "RECALL_RECORD_FORBIDDEN" {
		t.Fatalf("post-restart durable held.call reader must deny revoked caller, got %v", err)
	}
	authorized = true
	durableRaw, err := restartTool.Run(ctx, map[string]any{"handle": handle}, s1Ctx)
	testutil.FailErr(t, "post-restart authorized held.call reader", err)
	if !strings.Contains(durableRaw, "LIVE_AND_DURABLE") || !strings.Contains(durableRaw, `"state":"settled"`) {
		t.Fatalf("unexpected post-restart durable held.call result: %s", durableRaw)
	}

	// 3. Prune outcome row while live held call is still in heldReg:
	// revoked grant must still get RECALL_RECORD_FORBIDDEN, and authorized caller
	// must fail closed with INVOCATION_OUTCOME_UNAVAILABLE (never bypassing auth).
	outcomes.SetLimits(4<<20, 1)
	testutil.FailErr(t, "PruneSessionOutcomes while live", outcomes.PruneSessionOutcomes(ctx, "s1"))
	authorized = false
	_, err = liveTool.Run(ctx, map[string]any{"handle": handle}, s1Ctx)
	if !errors.As(err, &rej) || rej.Code != "RECALL_RECORD_FORBIDDEN" {
		t.Fatalf("pruned live protected call must still enforce revoked auth, got %v", err)
	}
	authorized = true
	_, err = liveTool.Run(ctx, map[string]any{"handle": handle}, s1Ctx)
	if !errors.As(err, &rej) || rej.Code != invocation.OutcomeUnavailableCode {
		t.Fatalf("pruned live protected call must fail closed with INVOCATION_OUTCOME_UNAVAILABLE, got %v", err)
	}
	// 4. Live protected call with missing TargetHandle fails closed with INVOCATION_OUTCOME_UNAVAILABLE.
	noTargetOut, err := heldReg.Run(ctx, heldcall.Spec{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "s1", ToolCallID: "call-notarget",
		Tool: "recall", ProtectedView: "terminal.output", ArgsDigest: "d-notarget", Budget: 1,
	}, func(_ context.Context) heldcall.Settled {
		return heldcall.Settled{Content: `{"ok":true}`, Outcome: api.ToolResultOutcomeCompleted}
	})
	testutil.FailErr(t, "hold no-target call", err)
	if noTargetOut.Handle != "" {
		_, err = liveTool.Run(ctx, map[string]any{"handle": noTargetOut.Handle}, s1Ctx)
		if !errors.As(err, &rej) || rej.Code != invocation.OutcomeUnavailableCode {
			t.Fatalf("live protected call without TargetHandle must fail closed, got %v", err)
		}
	}
}
