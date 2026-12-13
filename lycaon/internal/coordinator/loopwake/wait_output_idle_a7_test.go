package loopwake

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestOutputIdleConditionValidationAndSchemaProjection(t *testing.T) {
	invalidCases := []struct {
		name string
		cond map[string]any
	}{
		{"missing handles", map[string]any{"kind": "output_idle", "idle_ms": 100}},
		{"empty handles", map[string]any{"kind": "output_idle", "handles": []any{}, "idle_ms": 100}},
		{"two handles", map[string]any{"kind": "output_idle", "handles": []any{"h1", "h2"}, "idle_ms": 100}},
		{"missing idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}}},
		{"zero idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 0}},
		{"negative idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": -5}},
		{"over max idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 30001}},
		{"fractional idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 12.5}},
		{"string idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": "100"}},
		{"unknown field", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 100, "extra": true}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := resolveConditions([]any{tc.cond}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Valid boundary values: 1 and 30000.
	for _, ms := range []int{1, 30000} {
		sub, err := resolveConditions([]any{
			map[string]any{"kind": "output_idle", "handles": []any{"job-1"}, "idle_ms": ms},
		})
		testutil.FailErr(t, "valid output_idle", err)
		if len(sub.Conditions) != 1 || sub.Conditions[0].Kind != "output_idle" || sub.Conditions[0].IdleMS != ms {
			t.Fatalf("unexpected parsed condition: %+v", sub.Conditions)
		}
	}

	// Schema projection strips idle_ms when output_idle is disallowed.
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"conditions": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"kind":    map[string]any{"type": "string", "enum": []any{"process_done", "output_idle", "http_ready"}},
						"idle_ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 30000},
					},
				},
			},
		},
	}
	pruned := toolschema.PruneWaitConditionSchema(schema, []string{"http_ready"})
	conds := pruned["properties"].(map[string]any)["conditions"].(map[string]any)
	itemProps := conds["items"].(map[string]any)["properties"].(map[string]any)
	if _, exists := itemProps["idle_ms"]; exists {
		t.Fatal("expected idle_ms to be pruned when output_idle is not allowed")
	}
	kept := toolschema.PruneWaitConditionSchema(schema, []string{"output_idle"})
	keptProps := kept["properties"].(map[string]any)["conditions"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	if _, exists := keptProps["idle_ms"]; !exists {
		t.Fatal("expected idle_ms to be preserved when output_idle is allowed")
	}
}

func TestWaitOutputIdleSemanticsAndProfileEnforcement(t *testing.T) {
	ctx := t.Context()
	loop := NewLoopEngine()

	var mu sync.Mutex
	type handleState struct {
		sessionID    string
		running      bool
		hasOutput    bool
		lastActivity time.Time
	}
	handles := map[string]*handleState{
		"job-idle":   {sessionID: "sess-1", running: true, hasOutput: true, lastActivity: time.Now().Add(-500 * time.Millisecond)},
		"job-silent": {sessionID: "sess-1", running: true, hasOutput: false},
		"job-ended":  {sessionID: "sess-1", running: false, hasOutput: false},
		"job-other":  {sessionID: "sess-2", running: true, hasOutput: true, lastActivity: time.Now().Add(-500 * time.Millisecond)},
	}

	deps := busyWaitLoopDeps()
	deps.OutputActivity = func(sessionID, handle string) (bool, bool, bool, time.Time) {
		mu.Lock()
		defer mu.Unlock()
		st := handles[handle]
		if st == nil || st.sessionID != sessionID {
			return false, false, false, time.Time{}
		}
		return true, st.running, st.hasOutput, st.lastActivity
	}
	loop.SetDeps(deps)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterWaitTool", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
		ProfileConditions: map[string]map[string]bool{
			"implement":    {"process_done": true, "output_idle": true},
			"web_research": {"http_ready": true, "port_ready": true},
		},
		WorkerKnown: func(context.Context, string, string) bool { return false },
	}))

	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", Agent: "implement"}}

	// 1. Disallowed profile rejects with WAIT_CONDITION_NOT_ALLOWED.
	deniedCtx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", Agent: "web_research"}}
	_, err := reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-idle"}, "idle_ms": 100}},
	}, deniedCtx)
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "WAIT_CONDITION_NOT_ALLOWED" {
		t.Fatalf("expected WAIT_CONDITION_NOT_ALLOWED, got %v", err)
	}

	// 2. Wrong-session handle rejected with BACKGROUND_HANDLE_NOT_FOUND.
	_, err = reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-other"}, "idle_ms": 100}},
	}, tctx)
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "BACKGROUND_HANDLE_NOT_FOUND" {
		t.Fatalf("expected BACKGROUND_HANDLE_NOT_FOUND for cross-session handle, got %v", err)
	}

	// 3. Ended handle satisfies immediately.
	out, err := reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-ended"}, "idle_ms": 5000}},
	}, tctx)
	testutil.FailErr(t, "ended handle output_idle", err)
	var endedRes WaitToolResult
	testutil.FailErr(t, "decode ended result", json.Unmarshal([]byte(out), &endedRes))
	if endedRes.Status != "output_idle" || len(endedRes.Conditions) != 1 || endedRes.Conditions[0].Outcome != "ended" {
		t.Fatalf("expected immediate ended satisfaction, got %+v", endedRes)
	}

	// 4. Active handle with previous output already idle >= idle_ms satisfies immediately.
	out, err = reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-idle"}, "idle_ms": 100}},
	}, tctx)
	testutil.FailErr(t, "already-idle handle output_idle", err)
	var idleRes WaitToolResult
	testutil.FailErr(t, "decode idle result", json.Unmarshal([]byte(out), &idleRes))
	if idleRes.Status != "output_idle" || len(idleRes.Conditions) != 1 || idleRes.Conditions[0].Outcome != "idle" {
		t.Fatalf("expected immediate idle satisfaction, got %+v", idleRes)
	}

	// 5. Never-written active handle does NOT satisfy immediately; it parks.
	out, err = reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-silent"}, "idle_ms": 10}},
		"timeout_ms": 2000,
	}, tctx)
	testutil.FailErr(t, "never-written handle parks", err)
	var parkedRes WaitToolResult
	testutil.FailErr(t, "decode parked result", json.Unmarshal([]byte(out), &parkedRes))
	if parkedRes.Status != "parked" {
		t.Fatalf("expected never-written active handle to park, got %+v", parkedRes)
	}

	// Verify outputIdleConditionOutcome stays false for never-written active handle,
	// then becomes true once output arrives and idle_ms elapses.
	cond := awaitstore.Condition{Kind: "output_idle", Handles: []string{"job-silent"}, IdleMS: 10}
	if _, ok := loop.Subscriptions.outputIdleConditionOutcome("sess-1", cond); ok {
		t.Fatal("never-written active handle must not satisfy output_idle")
	}
	mu.Lock()
	handles["job-silent"].hasOutput = true
	handles["job-silent"].lastActivity = time.Now().Add(-20 * time.Millisecond)
	mu.Unlock()
	winner, ok := loop.Subscriptions.outputIdleConditionOutcome("sess-1", cond)
	if !ok || winner.Outcome != "idle" {
		t.Fatalf("expected idle satisfaction after output + idle_ms, got ok=%v winner=%+v", ok, winner)
	}
}
