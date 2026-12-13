package promptcache

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnreadertest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/bedrock"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/providers/vertexexpress"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/prompttest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type standingEqCoordFrame struct {
	ctx api.CoordinatorRunContext
}

func (f standingEqCoordFrame) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: f.ctx}, nil
}

func standingEqModuleRoot(t *testing.T) string {
	t.Helper()
	root := configlayout.FindModuleRoot()
	if root == "" {
		t.Fatal("configlayout.FindModuleRoot returned empty")
	}
	return root
}

var standingEqAnchorOnce sync.Once

func newStandingEqAssemblyEngine(t *testing.T, loaded func(string) map[string]bool) *assembly.AssemblyEngine {
	t.Helper()
	standingEqAnchorOnce.Do(setupanchor.Install)
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: standingEqModuleRoot(t)})
	rootsFn := func(_ context.Context, sess *api.Session) ([]map[string]any, int, string, int) {
		if sess == nil || strings.TrimSpace(sess.WorkspacePath) == "" {
			return nil, 0, "", 0
		}
		path := sess.WorkspacePath
		return []map[string]any{{
			"label":      "main",
			"path":       path,
			"is_primary": true,
			"is_active":  true,
		}}, 1, path, 0
	}
	fixture := turnreadertest.Fixture{
		Lister: prompttest.CoordinatorTools,
		Loaded: loaded,
		Roots:  rootsFn,
	}
	deps := assembly.AssemblyDeps{
		Prompts: pe,
		Injects: prompts.NewInjectRenderer(pe),
		Limits:  func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		CoordinatorFrame: standingEqCoordFrame{ctx: api.CoordinatorRunContext{
			WorkflowID:    "implement",
			CurrentPhase:  "work",
			AllowedAgents: spawn.AmbientAllowedAgents(),
		}},
		WorkspaceRoots: rootsFn,
		TurnReader:     fixture.TurnReader,
	}
	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(deps)
	return eng
}

func captureAdapterStandingPrefix(t *testing.T, adapter string, req modelcall.CompletionRequest) ([]byte, []byte) {
	t.Helper()
	var mu sync.Mutex
	var rawBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		rawBody = append([]byte(nil), body...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch adapter {
		case "anthropic":
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":5}}`))
		case "bedrock":
			_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":5}}`))
		case "openaicompat":
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105}}`))
		case "vertex":
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":5,"totalTokenCount":105}}`))
		default:
			http.Error(w, "unknown adapter", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	switch adapter {
	case "anthropic":
		p := anthropic.New("anthropic-eq", srv.URL, "test-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
			WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints})
		defer p.CloseIdleConnections()
		req.Model = "claude-sonnet-4-6"
		_, err := p.Complete(ctx, req)
		testutil.FailErr(t, "anthropic Complete", err)
	case "bedrock":
		p := bedrock.New("bedrock-eq", "us-east-1", "", []modelinfo.Entry{{ID: "anthropic.claude-sonnet-4-6-v1:0"}}).
			WithEndpoint(srv.URL).
			WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints})
		defer p.CloseIdleConnections()
		req.Model = "anthropic.claude-sonnet-4-6-v1:0"
		_, err := p.Complete(ctx, req)
		testutil.FailErr(t, "bedrock Complete", err)
	case "openaicompat":
		p := openaicompat.New("openai-eq", srv.URL, "test-key", []modelinfo.Entry{{ID: "gpt-5"}}).
			WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix})
		defer p.CloseIdleConnections()
		req.Model = "gpt-5"
		_, err := p.Complete(ctx, req)
		testutil.FailErr(t, "openaicompat Complete", err)
	case "vertex":
		p := vertexexpress.New("vertex-eq", srv.URL, "test-key", []modelinfo.Entry{{ID: "gemini-2.5-pro"}})
		defer p.CloseIdleConnections()
		req.Model = "gemini-2.5-pro"
		_, err := p.Complete(ctx, req)
		testutil.FailErr(t, "vertex Complete", err)
	default:
		t.Fatalf("unsupported adapter %q", adapter)
	}

	mu.Lock()
	captured := append([]byte(nil), rawBody...)
	mu.Unlock()
	if len(captured) == 0 {
		t.Fatalf("%s adapter did not send a request body", adapter)
	}

	var parsed map[string]any
	testutil.FailErr(t, "unmarshal "+adapter+" wire body", json.Unmarshal(captured, &parsed))
	var standingSlice map[string]any
	switch adapter {
	case "anthropic":
		standingSlice = map[string]any{
			"system": parsed["system"],
			"tools":  parsed["tools"],
		}
	case "bedrock":
		standingSlice = map[string]any{
			"system":     parsed["system"],
			"toolConfig": parsed["toolConfig"],
		}
	case "openaicompat":
		var lead []any
		if msgs, ok := parsed["messages"].([]any); ok {
			for _, m := range msgs {
				row, _ := m.(map[string]any)
				role, _ := row["role"].(string)
				if role != "system" && role != "developer" {
					break
				}
				lead = append(lead, row)
			}
		}
		standingSlice = map[string]any{
			"system_messages": lead,
			"tools":           parsed["tools"],
		}
	case "vertex":
		standingSlice = map[string]any{
			"systemInstruction": parsed["systemInstruction"],
			"tools":             parsed["tools"],
		}
	}
	standingBytes, err := json.Marshal(standingSlice)
	testutil.FailErr(t, "marshal "+adapter+" standing slice", err)
	return standingBytes, captured
}

func TestCrossSessionAndParallelWorkerStandingEqualityAcrossAdapters(t *testing.T) {
	ctx := context.Background()
	eng := newStandingEqAssemblyEngine(t, func(string) map[string]bool {
		return map[string]bool{"edit": true}
	})

	standingTools := []tools.ToolMeta{
		{Name: "read", Description: "Read a file", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
		{Name: "edit", Description: "Edit a file", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
	}
	mutatedTools := append(append([]tools.ToolMeta(nil), standingTools...), tools.ToolMeta{
		Name:        "web_search",
		Description: "Search the web",
		ArgsSchema:  map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
	})

	buildCoordReq := func(sessID, projectID string, posture api.SessionPosture, userText string, ts time.Time, reqTools []tools.ToolMeta) modelcall.CompletionRequest {
		sess := &api.Session{
			ID:            sessID,
			ProjectID:     projectID,
			Posture:       posture,
			AgentType:     orchestration.ProfileCoordinator,
			WorkspacePath: t.TempDir(),
		}
		eng.BeginPromptTurn(sess.ID, "")
		eng.SetTurnSurfaceID(sess.ID, "implement_dispatch")
		history := []api.Message{{
			ID:        "u-" + sessID,
			Role:      api.MessageRoleUser,
			Content:   userText,
			CreatedAt: ts,
		}}
		msgs, err := eng.BuildCompletionMessages(ctx, sess, history, nil)
		testutil.FailErr(t, "BuildCompletionMessages "+sessID, err)
		return modelcall.CompletionRequest{
			Messages: msgs,
			Tools:    reqTools,
			Debug: modelcall.RequestDebug{
				SessionID: sess.ID,
				ProjectID: sess.ProjectID,
				AgentType: sess.AgentType,
			},
		}
	}

	buildWorkerReq := func(workerID, parentID, assignmentText string, ts time.Time, reqTools []tools.ToolMeta) modelcall.CompletionRequest {
		standingMsg := api.Message{
			ID:                    "standing-" + workerID,
			Role:                  api.MessageRoleSystem,
			Content:               "You are an implementer worker in Painted Wolf Code. Follow repository policy and return grounded evidence.",
			PromptCacheBreakpoint: api.PromptCacheTierStanding,
		}
		assignmentMsg := api.Message{
			ID:        "assign-" + workerID,
			Role:      api.MessageRoleUser,
			Content:   assignmentText,
			CreatedAt: ts,
		}
		return modelcall.CompletionRequest{
			Messages: []api.Message{standingMsg, assignmentMsg},
			Tools:    reqTools,
			Debug: modelcall.RequestDebug{
				SessionID:       workerID,
				ParentSessionID: parentID,
				AgentType:       "implementer",
			},
		}
	}

	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	coordA := buildCoordReq("sess-alpha", "proj-1", api.SessionPostureBuild, "Investigate parser bug in alpha", t0, standingTools)
	coordB := buildCoordReq("sess-beta", "proj-2", api.SessionPostureBuild, "Refactor telemetry in beta with completely different prompt", t0.Add(3*time.Minute), standingTools)
	coordMutatedPosture := buildCoordReq("sess-gamma", "proj-3", api.SessionPostureSpec, "Spec posture run", t0.Add(5*time.Minute), standingTools)
	coordMutatedTools := buildCoordReq("sess-delta", "proj-4", api.SessionPostureBuild, "Extra tool run", t0.Add(6*time.Minute), mutatedTools)

	worker1 := buildWorkerReq("worker-1", "root-1", "Worker 1 assignment: inspect pkg/alpha", t0, standingTools)
	worker2 := buildWorkerReq("worker-2", "root-2", "Worker 2 assignment: inspect pkg/beta with different agent ID and brief", t0.Add(2*time.Minute), standingTools)
	workerMutated := buildWorkerReq("worker-3", "root-3", "Worker 3 assignment", t0.Add(4*time.Minute), mutatedTools)

	var anthropicRawA []byte
	for _, adapter := range []string{"anthropic", "bedrock", "openaicompat", "vertex"} {
		t.Run(adapter, func(t *testing.T) {
			standA, rawA := captureAdapterStandingPrefix(t, adapter, coordA)
			standB, _ := captureAdapterStandingPrefix(t, adapter, coordB)
			if !bytes.Equal(standA, standB) {
				t.Fatalf("%s: separate sessions with equal standing inputs diverged:\nsessA=%s\nsessB=%s", adapter, standA, standB)
			}
			if adapter == "anthropic" {
				anthropicRawA = rawA
			}

			standPosture, _ := captureAdapterStandingPrefix(t, adapter, coordMutatedPosture)
			if bytes.Equal(standA, standPosture) {
				t.Fatalf("%s: changing posture standing input did not change standing prefix", adapter)
			}
			standTools, _ := captureAdapterStandingPrefix(t, adapter, coordMutatedTools)
			if bytes.Equal(standA, standTools) {
				t.Fatalf("%s: adding a standing tool did not change standing prefix", adapter)
			}

			w1, _ := captureAdapterStandingPrefix(t, adapter, worker1)
			w2, _ := captureAdapterStandingPrefix(t, adapter, worker2)
			if !bytes.Equal(w1, w2) {
				t.Fatalf("%s: parallel workers with equal standing inputs diverged:\nw1=%s\nw2=%s", adapter, w1, w2)
			}
			wMut, _ := captureAdapterStandingPrefix(t, adapter, workerMutated)
			if bytes.Equal(w1, wMut) {
				t.Fatalf("%s: worker standing tool mutation did not change standing prefix", adapter)
			}
		})
	}

	// Verify different provider cache namespaces yield no assumed cross-namespace hit.
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc04-char4", func(s string) int { return max(1, len(s)/4) })
	prof := promptcachesim.ResolveProfile(providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	parsed, err := promptcachesim.ParseAnthropicRequest(anthropicRawA, prof, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "ParseAnthropicRequest", err)

	resA, err := sim.Simulate(promptcachesim.SimRequest{
		Profile: prof,
		Counter: counter,
		Namespace: promptcachesim.Namespace{
			RouteID:  "route-alpha",
			Endpoint: "https://api.anthropic.com",
			Model:    "claude-sonnet-4-6",
		},
		Parsed: parsed,
	})
	testutil.FailErr(t, "simulate namespace A", err)
	if resA.Bins.Read != 0 {
		t.Fatalf("first cold write should not read cache, got %d", resA.Bins.Read)
	}
	resB, err := sim.Simulate(promptcachesim.SimRequest{
		Profile: prof,
		Counter: counter,
		Namespace: promptcachesim.Namespace{
			RouteID:  "route-beta",
			Endpoint: "https://api.anthropic.com",
			Model:    "claude-sonnet-4-6",
		},
		Parsed: parsed,
	})
	testutil.FailErr(t, "simulate namespace B", err)
	if resB.Bins.Read != 0 {
		t.Fatalf("different cache namespaces must give no assumed hit, got Bins.Read=%d", resB.Bins.Read)
	}
}
