package heldtools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A2: Saved historical summarize and survey_repo results survive real
// held_result retrieval and SQL session resume/provider projection after
// retirement without re-execution or live offers.
func TestRetiredOrientationHeldResultsAndSessionResume(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	registry := heldcall.New(nil, nil)
	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	cases := []struct {
		tool, callID, invID, progID, handleRef, payload, wantKey, wantVal string
	}{
		{
			tool: "summarize", callID: "call-hist-sum", invID: "inv-hist-sum", progID: "prog-hist-sum",
			handleRef: "summarize#1", wantKey: "task", wantVal: "explain Alpha",
			payload: `{"task":"explain Alpha","anchors":[{"path":"audit.go","line":4,"excerpt":"func Alpha(n int) int {"}]}`,
		},
		{
			tool: "survey_repo", callID: "call-hist-survey", invID: "inv-hist-survey", progID: "prog-hist-survey",
			handleRef: "survey#1", wantKey: "bundle", wantVal: "layout_overview",
			payload: `{"bundle":"layout_overview","digest":"internal/auth layout"}`,
		},
	}

	resultTool := &ResultTool{Registry: registry}
	statusZero := 0
	var persisted []api.Message
	heldHandles := map[string]string{}

	for i, tc := range cases {
		release := make(chan struct{})
		outcome, err := registry.Run(ctx, heldcall.Spec{
			SessionID: sess.ID, ToolCallID: tc.callID, Tool: tc.tool,
			ArgsDigest: "digest-" + tc.tool, Budget: 5 * time.Millisecond,
		}, func(runCtx context.Context) heldcall.Settled {
			select {
			case <-release:
			case <-runCtx.Done():
			}
			return heldcall.Settled{Tool: tc.tool, Content: tc.payload, Outcome: api.ToolResultOutcomeCompleted}
		})
		testutil.FailErr(t, "hold "+tc.tool, err)
		if outcome.Handle == "" {
			t.Fatalf("%s was not held", tc.tool)
		}
		heldHandles[tc.tool] = outcome.Handle
		close(release)

		rawHeld, err := resultTool.Run(ctx, map[string]any{"handle": outcome.Handle, "wait_ms": 2000}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
			Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		})
		testutil.FailErr(t, "held_result "+tc.tool, err)

		var decoded map[string]any
		testutil.FailErr(t, "decode held_result "+tc.tool, json.Unmarshal([]byte(rawHeld), &decoded))
		if decoded["state"] != "settled" || decoded["outcome"] != "completed" || decoded["tool"] != tc.tool || decoded["handle"] != outcome.Handle {
			t.Fatalf("held_result(%s) = %v", tc.tool, decoded)
		}
		resMap, ok := decoded["result"].(map[string]any)
		if !ok || resMap[tc.wantKey] != tc.wantVal {
			t.Fatalf("held_result(%s) result[%q] = %v, want %q", tc.tool, tc.wantKey, resMap[tc.wantKey], tc.wantVal)
		}

		// Record historical call, command-backed receipt, and held_result linkage
		// in SQL so session resume reloads them without re-execution or live offers.
		now := time.Now().UTC().Add(time.Duration(i) * time.Second)
		heldCallID := "call-held-" + tc.tool
		persisted = append(persisted,
			api.Message{
				ID: "asst-" + tc.tool, Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel,
				Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, CreatedAt: now,
				ToolCalls: []api.ToolCall{
					{ID: tc.callID, Name: tc.tool, Args: map[string]any{"path": "audit.go"}},
					{ID: heldCallID, Name: "held_result", Args: map[string]any{"handle": outcome.Handle}},
				},
			},
			api.Message{
				ID: "res-" + tc.tool, Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
				Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted,
				Content: "[" + tc.handleRef + "]\n" + tc.payload, EvidenceHandles: []string{tc.handleRef}, CreatedAt: now,
				ToolResult: &api.ToolResult{
					Tool: tc.tool, ToolCallID: tc.callID, Content: "[" + tc.handleRef + "]\n" + tc.payload,
					Outcome: api.ToolResultOutcomeCompleted,
					Invocation: &api.InvocationReceipt{
						ID: tc.invID, Tool: tc.tool, ToolCallID: tc.callID, Invoked: true,
					},
					CommandProgram: &api.CommandProgramReceipt{
						ID: tc.progID, ParentReceiptID: tc.invID, State: "completed", StatusCode: &statusZero,
					},
				},
			},
			api.Message{
				ID: "held-res-" + tc.tool, Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
				Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted,
				Content: rawHeld, CreatedAt: now,
				ToolResult: &api.ToolResult{
					Tool: "held_result", ToolCallID: heldCallID, Content: rawHeld,
					Outcome: api.ToolResultOutcomeCompleted,
				},
			},
		)
	}

	testutil.FailErr(t, "append historical transcript", st.Transcript.AppendMessages(ctx, sess.ID, persisted...))
	reloaded, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "resume session transcript", err)
	if len(reloaded) != len(persisted) {
		t.Fatalf("reloaded messages = %d, want %d", len(reloaded), len(persisted))
	}

	projected := transcript.Project(reloaded)
	projByCallID := map[string]string{}
	for _, m := range projected {
		if m.ToolResult != nil && m.ToolResult.ToolCallID != "" {
			projByCallID[m.ToolResult.ToolCallID] = m.Content
		}
	}

	for _, tc := range cases {
		var found *api.Message
		for i := range reloaded {
			if reloaded[i].ID == "res-"+tc.tool {
				found = &reloaded[i]
				break
			}
		}
		if found == nil || found.ToolResult == nil || found.ToolResult.Tool != tc.tool || found.ToolResult.ToolCallID != tc.callID {
			t.Fatalf("resumed transcript lost %s tool identity/call linkage: %+v", tc.tool, found)
		}
		if transcript.CommandProvenance(found.ToolResult) == nil {
			t.Fatalf("resumed %s lost bound command provenance after retirement", tc.tool)
		}
		if got := projByCallID[tc.callID]; !strings.Contains(got, tc.payload) || !strings.Contains(got, tc.handleRef) {
			t.Fatalf("projected %s (call %s) missing payload/handle: %q", tc.tool, tc.callID, got)
		}
		heldCallID := "call-held-" + tc.tool
		if got := projByCallID[heldCallID]; !strings.Contains(got, heldHandles[tc.tool]) || !strings.Contains(got, tc.wantVal) {
			t.Fatalf("projected held_result (call %s) missing handle %q or value %q: %q", heldCallID, heldHandles[tc.tool], tc.wantVal, got)
		}
	}
}
