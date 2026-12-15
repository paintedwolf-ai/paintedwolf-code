package heldtools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/invocation"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResultToolProtectedAndDurableFallbackBehavior(t *testing.T) {
	t.Run("protected_live_call_fails_closed_without_auth_or_outcomes", func(t *testing.T) {
		registry := heldcall.New(nil, nil)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		outcome, err := registry.Run(t.Context(), heldcall.Spec{
			SessionID:     "s1",
			ToolCallID:    "tc-prot",
			Tool:          "recall",
			ProtectedView: "job.output",
			TargetHandle:  "job-1",
			ArgsDigest:    "d",
			Budget:        5 * time.Millisecond,
		}, func(ctx context.Context) heldcall.Settled {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return heldcall.Settled{Content: `{"ok":true}`, Outcome: api.ToolResultOutcomeCompleted}
		})
		testutil.FailErr(t, "hold protected call", err)

		// OutcomeAuth == nil fails closed with RECALL_RECORD_FORBIDDEN.
		_, err = run(t, &ResultTool{Registry: registry}, map[string]any{"handle": outcome.Handle})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "RECALL_RECORD_FORBIDDEN" {
			t.Fatalf("nil OutcomeAuth err = %v, want RECALL_RECORD_FORBIDDEN", err)
		}

		// Outcomes == nil with permitting OutcomeAuth fails closed with OUTCOME_UNAVAILABLE.
		toolNoStore := &ResultTool{
			Registry:    registry,
			OutcomeAuth: func(context.Context, invocation.OutcomeTuple) error { return nil },
		}
		_, err = run(t, toolNoStore, map[string]any{"handle": outcome.Handle})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != invocation.OutcomeUnavailableCode {
			t.Fatalf("nil Outcomes err = %v, want %s", err, invocation.OutcomeUnavailableCode)
		}
	})

	t.Run("durable_fallback_covers_missing_pending_and_succeeded_export", func(t *testing.T) {
		dir := t.TempDir()
		database := testdbfixture.Open(t, filepath.Join(dir, "held-durable.db"))
		const (
			projectID = "proj-held-dur"
			sessionID = "sess-held-dur"
		)
		testdbseed.InsertProject(t, database, projectID)
		testdbseed.InsertSession(t, database, sessionID, projectID)

		st := sessionstore.NewSQL(database)
		recorder := invocation.NewSQLRecorder(database)
		outcomes := invocation.NewOutcomeStore(database, dir)
		permitAll := func(context.Context, invocation.OutcomeTuple) error { return nil }

		emptyReg := heldcall.New(nil, nil)
		tool := &ResultTool{
			Registry:    emptyReg,
			Outcomes:    outcomes,
			OutcomeAuth: permitAll,
		}
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
			Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		}

		// 1. Unknown durable handle maps ErrOutcomeNotFound -> HELD_CALL_NOT_FOUND.
		_, err := tool.Run(t.Context(), map[string]any{"handle": "held-missing"}, tctx)
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "HELD_CALL_NOT_FOUND" {
			t.Fatalf("missing durable handle err = %v, want HELD_CALL_NOT_FOUND", err)
		}

		contract, _ := toolcontract.Lookup("recall")

		seedAssistantCall := func(msgID, callID string, args map[string]any) {
			t.Helper()
			testutil.FailErr(t, "append assistant tool call", st.Transcript.Append(t.Context(), sessionID, api.Message{
				ID:     msgID,
				Role:   api.MessageRoleAssistant,
				Origin: api.MessageOriginModel,
				ToolCalls: []api.ToolCall{{
					ID:        callID,
					Name:      "recall",
					Arguments: args,
				}},
			}))
		}

		// 2. Pending durable held outcome returns state="running".
		pendingArgs := map[string]any{
			"record": map[string]any{
				"view":   "job.output",
				"params": map[string]any{"handle": "job-pending", "cursor": 0},
			},
		}
		seedAssistantCall("asst-pending", "call-pending", pendingArgs)
		pendingRcpt, err := recorder.Begin(t.Context(), invocation.Start{
			ProjectID: projectID, SessionID: sessionID, AssistantMessageID: "asst-pending",
			ToolCallID: "call-pending", ToolName: "recall", Args: pendingArgs, Contract: contract,
		})
		testutil.FailErr(t, "begin pending receipt", err)
		pendingTuple := invocation.OutcomeTuple{
			ReceiptID:          pendingRcpt.ID,
			SessionID:          sessionID,
			ProjectID:          projectID,
			AssistantMessageID: "asst-pending",
			ToolCallID:         "call-pending",
			ToolName:           "recall",
			ViewName:           "job.output",
			TargetHandle:       "job-pending",
			ArgsDigest:         pendingRcpt.ArgsDigest,
		}
		testutil.FailErr(t, "mark held pending", outcomes.MarkHeldPending(t.Context(), pendingTuple, "held-pending-1"))
		rawPending, err := tool.Run(t.Context(), map[string]any{"handle": "held-pending-1"}, tctx)
		testutil.FailErr(t, "run durable pending", err)
		var pendingPayload map[string]any
		testutil.FailErr(t, "decode pending payload", json.Unmarshal([]byte(rawPending), &pendingPayload))
		if pendingPayload["state"] != "running" || pendingPayload["handle"] != "held-pending-1" {
			t.Fatalf("pending payload = %+v, want state=running", pendingPayload)
		}

		// 3. Settled durable export returns export metadata without inlining body.
		exportArgs := map[string]any{
			"record": map[string]any{
				"view":   "job.output",
				"params": map[string]any{"handle": "job-export", "cursor": 0},
			},
		}
		seedAssistantCall("asst-export", "call-export", exportArgs)
		exportRcpt, err := recorder.Begin(t.Context(), invocation.Start{
			ProjectID: projectID, SessionID: sessionID, AssistantMessageID: "asst-export",
			ToolCallID: "call-export", ToolName: "recall", Args: exportArgs, Contract: contract,
		})
		testutil.FailErr(t, "begin export receipt", err)
		exportTuple := invocation.OutcomeTuple{
			ReceiptID:          exportRcpt.ID,
			SessionID:          sessionID,
			ProjectID:          projectID,
			AssistantMessageID: "asst-export",
			ToolCallID:         "call-export",
			ToolName:           "recall",
			ViewName:           "job.output",
			TargetHandle:       "job-export",
			ArgsDigest:         exportRcpt.ArgsDigest,
		}
		exportBody := []byte("secret-body-sentinel-must-not-inline-704")
		exportSum := sha256.Sum256(exportBody)
		exportSHA := hex.EncodeToString(exportSum[:])
		exportBytes := int64(len(exportBody))
		testutil.FailErr(t, "mark export held pending", outcomes.MarkHeldPending(t.Context(), exportTuple, "held-export-1"))
		testutil.FailErr(t, "complete export held outcome", outcomes.CompleteHeldOutcome(t.Context(), invocation.OutcomeRecord{
			Tuple:      exportTuple,
			HeldHandle: "held-export-1",
			HeldState:  "settled",
			Outcome:    api.ToolResultOutcomeCompleted,
			FactsJSON:  `{"codes":["EXPORT_OK"]}`,
			Export: invocation.OutcomeExport{
				Status:  "succeeded",
				RelPath: "@output/exported.txt",
				SHA256:  exportSHA,
				Bytes:   exportBytes,
			},
		}, exportBody))
		rawExport, err := tool.Run(t.Context(), map[string]any{"handle": "held-export-1"}, tctx)
		testutil.FailErr(t, "run durable export", err)
		if strings.Contains(rawExport, string(exportBody)) {
			t.Fatalf("exported body sentinel leaked into returned payload: %s", rawExport)
		}
		var exportPayload map[string]any
		testutil.FailErr(t, "decode export payload", json.Unmarshal([]byte(rawExport), &exportPayload))
		if exportPayload["state"] != "settled" || exportPayload["outcome"] != "completed" {
			t.Fatalf("export payload = %+v, want settled/completed", exportPayload)
		}
		resMap, ok := exportPayload["result"].(map[string]any)
		if !ok || resMap["export_status"] != "succeeded" || resMap["export_rel_path"] != "@output/exported.txt" {
			t.Fatalf("export result = %+v, want export metadata", exportPayload["result"])
		}
		if resMap["export_sha256"] != exportSHA {
			t.Fatalf("export_sha256 = %v, want %q", resMap["export_sha256"], exportSHA)
		}
		if resMap["export_bytes"] != float64(exportBytes) {
			t.Fatalf("export_bytes = %v, want %d", resMap["export_bytes"], exportBytes)
		}
	})
}
