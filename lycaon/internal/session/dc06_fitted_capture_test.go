package session_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolschema"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const dc06SessionHardContextTokens = 200000

type dc06ScriptedClient struct {
	steps []modelcall.StreamChunk
	idx   int
	reqs  []modelcall.CompletionRequest
}

func (c *dc06ScriptedClient) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	c.reqs = append(c.reqs, req)
	return &modelcall.Completion{Content: "Done."}, nil
}

func (c *dc06ScriptedClient) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.reqs = append(c.reqs, req)
	ch := make(chan modelcall.StreamChunk, 2)
	if c.idx < len(c.steps) {
		step := c.steps[c.idx]
		c.idx++
		ch <- step
	} else {
		ch <- modelcall.StreamChunk{Content: "Done."}
	}
	ch <- modelcall.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

type dc06SessionHarness struct {
	mgr   *session.Host
	store *store.Repositories
	sess  *wire.Session
	llm   *dc06ScriptedClient
}

type dc06Summarizer struct{}

func (dc06Summarizer) Summarize(_ context.Context, _, _ string, _ int) (string, error) {
	return "Compacted prior exploration turns.", nil
}

type emptyToolsRegistry struct {
	tools.ToolRegistry
}

func (emptyToolsRegistry) List() []tools.ToolMeta { return nil }

func newDC06SessionHarness(t *testing.T, limits settings.SessionLimits, steps []modelcall.StreamChunk, withTools bool) dc06SessionHarness {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "dc06-fitted.db")
	st := store.NewSQL(sqlDB)
	prog := progress.NewSQLStore(sqlDB, st)
	client := &dc06ScriptedClient{steps: steps}
	var reg tools.ToolRegistry
	if withTools {
		rt := newContextualToolsRuntime(t, configlayout.FindModuleRoot())
		dreg := rt.Registry
		schemas, err := toolschema.LoadBundled()
		testutil.FailErr(t, "LoadBundled", err)
		for _, name := range []string{"read", "instruct_worker", "wait", "task", "worker_history", "pack_board", "promote_overlay"} {
			n := name
			meta, ok := schemas.ToolMeta(n)
			if !ok {
				continue
			}
			_ = dreg.RegisterDefinition(tools.Definition{
				Meta: tools.ToolMeta{Name: meta.Name, Description: meta.Description, ArgsSchema: meta.ArgsSchema},
				Handler: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
					return "ok:" + n, nil
				},
			})
		}
		if meta, ok := schemas.ToolMeta("update_progress"); ok {
			_ = dreg.RegisterDefinition(tools.Definition{
				Meta:    tools.ToolMeta{Name: meta.Name, Description: meta.Description, ArgsSchema: meta.ArgsSchema},
				Handler: reporting.ProgressHandler(prog, func(_ context.Context, id string) string { return id }, nil),
			})
		}
		reg = dreg
	} else {
		reg = emptyToolsRegistry{ToolRegistry: toolstest.NewRegistry()}
	}
	mgr := session.NewHost(st, session.Models{Client: client, Limits: limits}, reg)
	mgr.SetProgressStore(prog)
	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg.HardCeilingTokens = dc06SessionHardContextTokens
	cfg.TargetTokens = 100
	cfg.ChunkTokenThreshold = 50
	cfg.ChunkStrategyDefault = "truncate"
	cfg.ChunkMinSavingsTokens = 100
	cfg.ChunkTargetTokens = 30
	mgr.Runner.History.SetCompactor(compaction.NewSimpleCompactor(cfg, dc06Summarizer{}))
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "InstallAnchorRegistry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	if withTools {
		wirePromptTestManager(t, mgr)
	} else {
		oartest.InstallCloseoutPolicy(t, mgr)
		wireBundledToolPolicyForTest(t, mgr)
	}
	sess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return dc06SessionHarness{mgr: mgr, store: st, sess: sess, llm: client}
}

func logDC06SessionFitted(t *testing.T, branch string, req modelcall.CompletionRequest) {
	t.Helper()
	var bps []providerwire.PromptCacheBreakpoint
	standingIdx, historyIdx, cueIdx, boardIdx := -1, -1, -1, -1
	cueCode := ""
	for i, m := range req.Messages {
		if m.PromptCacheBreakpoint != wire.PromptCacheTierNone {
			bps = append(bps, providerwire.PromptCacheBreakpoint{Index: i, Tier: m.PromptCacheBreakpoint})
			if m.PromptCacheBreakpoint == wire.PromptCacheTierStanding {
				standingIdx = i
			}
			if m.PromptCacheBreakpoint == wire.PromptCacheTierHistory {
				historyIdx = i
			}
		}
		if m.ID == "host-plan-completion-cue" {
			cueIdx = i
			cueCode = m.HostSignalID
		}
		if m.ID == "host-pack-board" {
			boardIdx = i
		}
	}
	proseBytes, guidanceBytes, evidenceBytes := 0, 0, 0
	for i, m := range req.Messages {
		if standingIdx >= 0 && i <= standingIdx {
			proseBytes += len(m.Content)
			continue
		}
		if len(m.ContentParts) > 0 {
			for _, p := range m.ContentParts {
				if p.Authority == wire.ContentAuthoritySystem {
					guidanceBytes += len(p.Content)
				} else {
					evidenceBytes += len(p.Content)
				}
			}
			continue
		}
		if m.Authority == wire.ContentAuthoritySystem {
			guidanceBytes += len(m.Content)
		} else {
			evidenceBytes += len(m.Content)
		}
	}
	sysBlocks, wireMsgs := anthropic.ProjectMessages(req.Messages, bps, false, "sess-dc06", "anthropic", "claude-sonnet-4-5")
	wireTools := anthropic.ProjectTools(req.Tools)
	schemaJSON, err := json.Marshal(wireTools)
	testutil.FailErr(t, "marshal wire tools", err)
	fullJSON, err := json.Marshal(map[string]any{"system": sysBlocks, "messages": wireMsgs, "tools": wireTools})
	testutil.FailErr(t, "marshal full wire", err)
	toolNames := make([]string, 0, len(req.Tools))
	for _, tm := range req.Tools {
		toolNames = append(toolNames, tm.Name)
	}
	estTokens := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages)) + len(schemaJSON)/4
	availTokens := dc06SessionHardContextTokens - estTokens
	t.Logf("DC06_SESSION_FITTED branch=%s tool_use=%v tools=%d tool_names=%v prose=%d guidance=%d evidence=%d schema=%d total_wire=%d est_tokens=%d avail_tokens=%d standing_idx=%d history_idx=%d cue_idx=%d board_idx=%d cue=%q msgs=%d",
		branch, req.ToolUse, len(req.Tools), toolNames, proseBytes, guidanceBytes, evidenceBytes, len(schemaJSON), len(fullJSON), estTokens, availTokens, standingIdx, historyIdx, cueIdx, boardIdx, cueCode, len(req.Messages))
	if branch == "ordinary_no_tools" && (len(req.Tools) != 0 || len(schemaJSON) != 2) {
		t.Fatalf("ordinary_no_tools expected 0 tools and 2B schema, got tools=%d schema=%d", len(req.Tools), len(schemaJSON))
	}
	if branch == "forced_closeout" && req.ToolUse != modelcall.ToolUseForbidden {
		t.Fatalf("forced_closeout expected ToolUseForbidden, got %v", req.ToolUse)
	}
}

func seedArgs(labels ...string) map[string]any {
	rows := make([]any, 0, len(labels))
	for _, l := range labels {
		rows = append(rows, map[string]any{"label": l})
	}
	return map[string]any{"replace": rows}
}

func deliverRealWorkerKick(t *testing.T, h dc06SessionHarness, jobID, digest string) {
	t.Helper()
	h.mgr.Coordinator.Guidance.Emit(t.Context(), h.sess.ID, anchor.WorkerTaskFinished, anchor.Envelope{
		Subject:      jobID,
		WorkerDigest: digest,
	})
	testutil.FailErr(t, "DeliverPending", h.mgr.Coordinator.Guidance.DeliverPending(t.Context(), h.sess.ID))
}

func appendResolvedWake(t *testing.T, h dc06SessionHarness) {
	t.Helper()
	err := h.store.Transcript.AppendMessages(t.Context(), h.sess.ID, wire.Message{
		ID: "wake-1", Role: wire.MessageRoleUser, Origin: wire.MessageOriginHost,
		Authority: wire.ContentAuthoritySystem, TrustTier: wire.ContentTrustTierTrusted,
		Kind: wire.MessageKindHostLoopWake, HostSignalID: "loop.wake", Visibility: wire.MessageVisibilityInternal,
		Content: "Wait ended: all_workers_idle (satisfied)",
	})
	testutil.FailErr(t, "append wake", err)
}

// TestDC06SessionFittedProviderCapture exercises the real production session
// pipeline (AssemblyEngine + promptsource.Model.Build + History.FitRequest +
// ForceCompact + DeliverPending + real bundled tool schemas + Anthropic wire
// serialization) with zero hand-assigned cache markers or mock FitRequest.
func TestDC06SessionFittedProviderCapture(t *testing.T) {
	ctx := t.Context()

	runAndLog := func(name string, limits settings.SessionLimits, withTools bool, steps []modelcall.StreamChunk, setup func(dc06SessionHarness), prompt string) {
		t.Helper()
		h := newDC06SessionHarness(t, limits, steps, withTools)
		if setup != nil {
			setup(h)
		}
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, prompt)
		testutil.FailErr(t, "Prompt "+name, err)
		if len(h.llm.reqs) == 0 {
			t.Fatalf("%s: no fitted request captured", name)
		}
		logDC06SessionFitted(t, name, h.llm.reqs[len(h.llm.reqs)-1])
	}

	defLimits := settings.DefaultSessionLimits()

	// 1-3: Zero, one, and many pending items through real update_progress + completioncue.
	runAndLog("zero_pending", defLimits, true, []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Settled."},
	}, nil, "Complete single card.")

	runAndLog("one_pending", defLimits, true, []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Continuing."},
	}, nil, "Complete two cards.")

	runAndLog("many_pending", defLimits, true, []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2", "P3", "P4")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Continuing."},
	}, nil, "Complete four cards.")

	// 4-6: Fresh kick, historical kick, mixed historical+live kick via real DeliverPending.
	runAndLog("fresh_kick", defLimits, true, []modelcall.StreamChunk{{Content: "Acting."}}, func(h dc06SessionHarness) {
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: partial findings in src/a.go.")
	}, "Review fresh worker result.")

	runAndLog("historical_kick", defLimits, true, []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{}}}},
		{Content: "Continuing."},
	}, func(h dc06SessionHarness) {
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: partial findings in src/a.go.")
	}, "Review and continue.")

	runAndLog("mixed_hist_live_kick", defLimits, true, []modelcall.StreamChunk{
		{Content: "First turn."},
		{Content: "Second turn."},
	}, func(h dc06SessionHarness) {
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: first wave.")
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Ack first wave.")
		testutil.FailErr(t, "first prompt", err)
		deliverRealWorkerKick(t, h, "job-2", "Host worker digest: second wave.")
	}, "Handle second wave.")

	// 7-8: Ordinary no-tools vs forced closeout (real MaxToolIterations).
	runAndLog("ordinary_no_tools", defLimits, false, []modelcall.StreamChunk{{Content: "Summary."}}, nil, "Summarize state.")
	forcedLimits := defLimits
	forcedLimits.MaxIterations = 2
	runAndLog("forced_closeout", forcedLimits, true, []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2", "P3")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Forced closeout."},
	}, nil, "Run until forced closeout.")

	// 9: Real ForceCompact + History.Load + FitRequest.
	runAndLog("real_compaction", defLimits, true, []modelcall.StreamChunk{
		{Content: strings.Repeat("Detailed exploration log line.\n", 200)},
		{Content: "After compaction."},
	}, func(h dc06SessionHarness) {
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: long exploration findings.")
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Initial exploration.")
		testutil.FailErr(t, "pre-compact prompt", err)
		_, err = h.mgr.Runner.History.ForceCompact(ctx, h.sess.ID)
		testutil.FailErr(t, "ForceCompact", err)
	}, "Continue after compaction.")

	// 10: Real reconstructed retry (unoffered tool call -> TOOL_NOT_OFFERED -> retry turn).
	runAndLog("reconstructed_retry", defLimits, true, []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c-bad", Name: "unoffered_tool_probe", Args: map[string]any{}}}},
		{Content: "Recovered after rejection."},
	}, nil, "Attempt unavailable tool then recover.")

	// 11: Tool+text note.
	runAndLog("tool_and_text_note", defLimits, true, []modelcall.StreamChunk{
		{Content: "Progress note beside tool call.", ToolCalls: []wire.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{}}}},
		{Content: "Done."},
	}, nil, "Read with status note.")
}
