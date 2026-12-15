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
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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
