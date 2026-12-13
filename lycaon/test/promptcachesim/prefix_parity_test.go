package promptcachesim_test

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnreadertest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	nativegenprovider "github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/prompttest"
	"github.com/lycaon/lycaon/pkg/api"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

type parityCoordFrame struct{ ctx api.CoordinatorRunContext }

func (f parityCoordFrame) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: f.ctx}, nil
}

func parityPolicyMsg(rootID, path, content string) api.Message {
	return api.Message{
		ID:        "host-agent-policy-parity/" + rootID + "/" + path,
		Role:      api.MessageRoleSystem,
		Content:   content,
		Origin:    api.MessageOriginProject,
		Authority: api.ContentAuthorityDeveloper,
		TrustTier: api.ContentTrustTierTrusted,
		SourceContext: &api.SourceContext{
			Locations: []api.NavigationTarget{{
				ProjectID: "proj",
				RootID:    rootID,
				Path:      path,
				EntryKind: api.NavigationEntryKindFile,
			}},
		},
	}
}

func parityModuleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func newPrefixParityEngine(t *testing.T) *assembly.AssemblyEngine {
	t.Helper()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: parityModuleRoot(t)})
	rootPolicy := parityPolicyMsg("r1", "AGENTS.md", "Root policy: always run ./task.")
	nestedPolicy := parityPolicyMsg("r1", "sub/AGENTS.md", "Nested policy: sub/ owns its own fixtures.")
	overlayPolicy := parityPolicyMsg("r1", ".paintedwolf/AGENTS.md", "Overlay policy: keep prefixes stable.")

	roots := func(_ context.Context, sess *api.Session) ([]map[string]any, int, string, int) {
		if sess == nil || strings.TrimSpace(sess.WorkspacePath) == "" {
			return nil, 0, "", 0
		}
		return []map[string]any{{
			"label":      "main",
			"path":       sess.WorkspacePath,
			"is_primary": true,
			"is_active":  true,
		}}, 1, sess.WorkspacePath, 0
	}
	deps := assembly.AssemblyDeps{
		Prompts: pe,
		Injects: prompts.NewInjectRenderer(pe),
		Limits:  func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		CoordinatorFrame: parityCoordFrame{ctx: api.CoordinatorRunContext{
			WorkflowID:    "implement",
			CurrentPhase:  "work",
			AllowedAgents: spawn.AmbientAllowedAgents(),
		}},
		WorkspaceRoots: roots,
		AgentsMD: assembly.AgentsMD{
			Index: func(context.Context, *api.Session) (api.Message, bool) {
				return api.Message{
					Role:      api.MessageRoleSystem,
					Content:   "Available AGENTS.md files:\n- AGENTS.md\n- sub/AGENTS.md",
					Origin:    api.MessageOriginProject,
					Authority: api.ContentAuthorityDeveloper,
					TrustTier: api.ContentTrustTierTrusted,
				}, true
			},
			RootPolicies: func(context.Context, *api.Session) assembly.AgentsMDPolicyDelivery {
				return assembly.AgentsMDPolicyDelivery{
					Messages:            []api.Message{rootPolicy, overlayPolicy},
					ActiveRootID:        "r1",
					ActiveRootHasNested: true,
				}
			},
			Policies: func(context.Context, *api.Session, []api.Message) (assembly.AgentsMDPolicyDelivery, error) {
				return assembly.AgentsMDPolicyDelivery{
					Messages:            []api.Message{rootPolicy, nestedPolicy, overlayPolicy},
					ActiveRootID:        "r1",
					ActiveRootHasNested: true,
				}, nil
			},
		},
	}
	deps.TurnReader = (turnreadertest.Fixture{
		Lister: prompttest.CoordinatorTools,
		Roots:  roots,
	}).TurnReader
	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(deps)
	return eng
}

func TestKnownPrefixMatchesLiveSharedPrefixAcrossAdapters(t *testing.T) {
	cat := loadShippedCatalog(t)
	scenarios := []struct {
		name    string
		history []api.Message
	}{
		{
			name:    "empty_history_with_root_and_nested_guidance",
			history: nil,
		},
		{
			name: "non_empty_history_with_root_and_nested_guidance",
			history: []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Content: "Inspect the package."},
				{ID: "a1", Role: api.MessageRoleAssistant, Content: "I will check the files."},
			},
		},
		{
			name: "coalesced_same_role_content_blocks",
			history: []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Content: "First user block."},
				{ID: "u2", Role: api.MessageRoleUser, Content: "Second consecutive user block."},
				{ID: "a1", Role: api.MessageRoleAssistant, Content: "Acknowledged both blocks."},
				{ID: "u3", Role: api.MessageRoleUser, Content: "Third user block before nested guidance."},
			},
		},
		{
			name: "tool_exchange_history_before_nested_guidance",
			history: []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Content: "Read main.go"},
				{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", WireID: "tooluse_1", Name: "read", Args: map[string]any{"path": "main.go"}}}},
				{ID: "t1", Role: api.MessageRoleTool, Content: "package main", ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "read", Content: "package main"}},
				{ID: "a2", Role: api.MessageRoleAssistant, Content: "Done reading main.go."},
			},
		},
	}

	adapters := []struct {
		name    string
		kind    string
		profile string
		model   string
		caps    modelinfo.ModelCapabilities
	}{
		{name: "anthropic", kind: "anthropic", profile: "anthropic", model: "claude-sonnet-4-5"},
		{name: "bedrock-claude", kind: "bedrock", profile: "bedrock", model: "anthropic.claude-sonnet-4-20250514-v1:0"},
		{name: "bedrock-nova", kind: "bedrock", profile: "bedrock", model: "amazon.nova-2-lite-v1:0"},
		{name: "openai-gpt56", kind: "openai", profile: "openai", model: "gpt-5.6"},
		{name: "openrouter-anthropic", kind: "openrouter", profile: "openrouter", model: "anthropic/claude-sonnet-4-5"},
		{name: "lmstudio-preamble-only", kind: "lmstudio", profile: "local", model: "local-qwen"},
		{name: "vertex-express", kind: "vertex-express", profile: "implicit", model: "gemini-2.5-pro"},
		{name: "ollama", kind: "ollama", profile: "ollama", model: "qwen3:8b"},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			engine := newPrefixParityEngine(t)
			sess := &api.Session{
				ID:              "parity-" + sc.name,
				Posture:         api.SessionPostureBuild,
				AgentType:       orchestration.ProfileCoordinator,
				WorkspaceRootID: "r1",
				WorkspacePath:   t.TempDir(),
			}
			frame, err := engine.BuildKnownPrefix(t.Context(), sess, sc.history, inject.CoordinatorTurnFrame{
				RunContext: api.CoordinatorRunContext{
					WorkflowID:    "implement",
					CurrentPhase:  "work",
					AllowedAgents: spawn.AmbientAllowedAgents(),
				},
			})
			testutil.FailErr(t, "build known prefix", err)
			turnFrame := inject.CoordinatorTurnFrame{
				RunContext: api.CoordinatorRunContext{
					WorkflowID:    "implement",
					CurrentPhase:  "work",
					AllowedAgents: spawn.AmbientAllowedAgents(),
				},
			}
			engine.BeginPromptTurn(sess.ID)
			engine.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(turnFrame.RunContext, sess, sc.history).SurfaceID)
			live, err := engine.BuildCompletionMessages(t.Context(), sess, sc.history, &turnFrame)
			testutil.FailErr(t, "build live completion messages", err)
			if len(frame) == 0 || len(live) <= len(frame) {
				t.Fatalf("unexpected message counts: known=%d live=%d", len(frame), len(live))
			}

			for _, ad := range adapters {
				t.Run(ad.name, func(t *testing.T) {
					basePol := cat.Profiles[ad.profile]
					basePol.Profile = ad.profile
					mc := modelCase{model: ad.model, caps: ad.caps}

					knownReq := modelcall.CompletionRequest{
						Model:    ad.model,
						Messages: frame,
						Debug:    modelcall.RequestDebug{SessionID: sess.ID},
					}
					liveReq := modelcall.CompletionRequest{
						Model:    ad.model,
						Messages: live,
						Debug:    modelcall.RequestDebug{SessionID: sess.ID},
					}
					knownParsed, _, _ := parseCatalogAdapterRequest(t, ad.kind, ad.name, basePol, mc, knownReq)
					liveParsed, _, _ := parseCatalogAdapterRequest(t, ad.kind, ad.name, basePol, mc, liveReq)

					assertParsedPrefixParity(t, ad.name, knownParsed, liveParsed)
				})
			}

			t.Run("nativegen", func(t *testing.T) {
				knownReq := modelcall.CompletionRequest{Messages: frame, ToolProtocol: modelcall.ToolProtocolNative}
				liveReq := modelcall.CompletionRequest{Messages: live, ToolProtocol: modelcall.ToolProtocolNative}
				knownRender, err := nativegenprovider.PrepareRender(knownReq)
				testutil.FailErr(t, "nativegen PrepareRender known", err)
				liveRender, err := nativegenprovider.PrepareRender(liveReq)
				testutil.FailErr(t, "nativegen PrepareRender live", err)
				assertNativeGenPrefixParity(t, knownRender, liveRender)
			})
		})
	}
}

func assertNativeGenPrefixParity(t *testing.T, known, live nativegenprovider.PreparedRender) {
	t.Helper()
	if known.KnownPrefixMessages != len(known.Messages) {
		t.Fatalf("nativegen known.KnownPrefixMessages = %d, want %d", known.KnownPrefixMessages, len(known.Messages))
	}
	if known.CheckpointMessages != live.CheckpointMessages {
		t.Fatalf("nativegen checkpoint boundary diverged: known=%d live=%d", known.CheckpointMessages, live.CheckpointMessages)
	}
	if live.KnownPrefixMessages != known.KnownPrefixMessages {
		t.Fatalf("nativegen known-prefix boundary diverged: known=%d live=%d", known.KnownPrefixMessages, live.KnownPrefixMessages)
	}
	if len(live.Messages) < known.KnownPrefixMessages {
		t.Fatalf("nativegen live messages (%d) < known prefix (%d)", len(live.Messages), known.KnownPrefixMessages)
	}
	for i := range known.Messages {
		if !bytes.Equal(known.Messages[i], live.Messages[i]) {
			t.Fatalf("nativegen message %d diverged:\nknown=%s\nlive=%s", i, known.Messages[i], live.Messages[i])
		}
	}
	if len(known.Tools) != len(live.Tools) {
		t.Fatalf("nativegen tools length diverged: known=%d live=%d", len(known.Tools), len(live.Tools))
	}
	for i := range known.Tools {
		if !bytes.Equal(known.Tools[i], live.Tools[i]) {
			t.Fatalf("nativegen tool %d diverged:\nknown=%s\nlive=%s", i, known.Tools[i], live.Tools[i])
		}
	}
}

func assertParsedPrefixParity(t *testing.T, adapter string, known, live *sim.ParsedRequest) {
	t.Helper()
	if len(known.Positions) == 0 {
		t.Fatalf("%s: known prefix produced zero wire positions", adapter)
	}
	if len(live.Positions) < len(known.Positions) {
		t.Fatalf("%s: live positions (%d) < known positions (%d)", adapter, len(live.Positions), len(known.Positions))
	}
	for i, kp := range known.Positions {
		lp := live.Positions[i]
		if kp.Section != lp.Section || kp.BlockType != lp.BlockType || kp.ContentHash != lp.ContentHash {
			t.Fatalf("%s: wire position %d diverged between known-prefix and live request: known=(section=%s type=%s hash=%s) live=(section=%s type=%s hash=%s)",
				adapter, i, kp.Section, kp.BlockType, kp.ContentHash[:12], lp.Section, lp.BlockType, lp.ContentHash[:12])
		}
	}
}
