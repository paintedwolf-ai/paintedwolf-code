package session_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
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
	prog  progress.Store
	sess  *wire.Session
	llm   *dc06ScriptedClient
}

type dc06Summarizer struct{}

func (dc06Summarizer) Summarize(_ context.Context, _, _ string, _ int) (string, error) {
	return "Compacted prior exploration turns.", nil
}

type dc06SessionBoard struct {
	seq atomic.Int64
}

func (b *dc06SessionBoard) BuildBoardSnapshot(context.Context, string, string, string, wire.BoardDetailLevel, []projectroot.RootRef) (*wire.BoardSnapshot, error) {
	n := b.seq.Add(1)
	return &wire.BoardSnapshot{
		Host:            &wire.BoardHostSlice{OS: fmt.Sprintf("linux-%d", n)},
		PackContentHash: fmt.Sprintf("dc06-board-%d", n),
	}, nil
}

func (*dc06SessionBoard) FormatBoardInject(wire.BoardSnapshot, bool, time.Time) (string, bool) {
	return "Pack board: active coordinator items.", true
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
	var rtMeta func(*session.Host)
	if withTools {
		rt := newContextualToolsRuntime(t, configlayout.FindModuleRoot())
		dreg := rt.Registry
		schemas, err := toolschema.LoadBundled()
		testutil.FailErr(t, "LoadBundled", err)
		rt.Executor.Metadata.SetToolSchemas(schemas)
		for _, name := range []string{"command", "instruct_worker", "wait", "task", "worker_history", "pack_board", "promote_overlay"} {
			n := name
			err := dreg.Register(n, func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				return "ok:" + n, nil
			})
			testutil.FailErr(t, "register "+n, err)
		}
		err = dreg.Register("update_progress", reporting.ProgressHandler(prog, func(_ context.Context, id string) string { return id }, nil))
		testutil.FailErr(t, "register update_progress", err)
		reg = dreg
		rtMeta = func(m *session.Host) {
			m.Coordinator.Guards.SetToolMetadata(rt.Executor.Metadata)
		}
	} else {
		reg = emptyToolsRegistry{ToolRegistry: toolstest.NewRegistry()}
	}

	mgr := session.NewHost(st, session.Models{Client: client, Limits: limits}, reg)
	mgr.SetProjectRegistry(project.NewSQLRegistry(sqlDB))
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
	testutil.FailErr(t, "LoadRequiredAgentRegistry", orchestration.LoadRequiredAgentRegistry(context.Background(), agents))
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "InstallAnchorRegistry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	board := &dc06SessionBoard{}
	mgr.Coordinator.Runtime.SetBoardInject(board, board, nil)
	mgr.Coordinator.Runtime.Board().SetInjectRenderer(nil)

	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	oartest.InstallCloseoutPolicy(t, mgr)
	if rtMeta != nil {
		rtMeta(mgr)
	}
	wireBundledToolPolicyForTest(t, mgr)

	sess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.BindSessionWorkspace(t, sqlDB, sess.ID, dir)
	testutil.FailErr(t, "SetAgentType", mgr.Chats.SetAgentType(t.Context(), sess.ID, orchestration.ProfileCoordinator))
	sess.AgentType = orchestration.ProfileCoordinator
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-"+sess.ID, sess.ID, testdbseed.DefaultProjectID)
	return dc06SessionHarness{mgr: mgr, store: st, prog: prog, sess: sess, llm: client}
}

type dc06FittedMetrics struct {
	toolUse       modelcall.ToolUse
	toolNames     []string
	proseBytes    int
	guidanceBytes int
	evidenceBytes int
	schemaBytes   int
	totalWire     int
	estTokens     int
	availTokens   int
	standingIdx   int
	historyIdx    int
	cueIdx        int
	boardIdx      int
	cueCode       string
	liveSysParts  int
	histNoneParts int
	blocks        []string
}

func inspectDC06Fitted(t *testing.T, branch string, req modelcall.CompletionRequest) dc06FittedMetrics {
	t.Helper()
	var bps []providerwire.PromptCacheBreakpoint
	m := dc06FittedMetrics{
		toolUse:     req.ToolUse,
		standingIdx: -1,
		historyIdx:  -1,
		cueIdx:      -1,
		boardIdx:    -1,
	}
	for i, msg := range req.Messages {
		if msg.PromptCacheBreakpoint != wire.PromptCacheTierNone {
			bps = append(bps, providerwire.PromptCacheBreakpoint{Index: i, Tier: msg.PromptCacheBreakpoint})
			if msg.PromptCacheBreakpoint == wire.PromptCacheTierStanding {
				m.standingIdx = i
			}
			if msg.PromptCacheBreakpoint == wire.PromptCacheTierHistory {
				m.historyIdx = i
			}
		}
		if msg.ID == "host-plan-completion-cue" {
			m.cueIdx = i
			m.cueCode = msg.HostSignalID
		}
		if msg.ID == "host-pack-board" || (msg.Role == wire.MessageRoleSystem && strings.Contains(msg.Content, "## Pack board (host)")) {
			m.boardIdx = i
		}
		for _, p := range msg.ContentParts {
			if p.Source == "kick_instruction" && p.Authority == wire.ContentAuthoritySystem {
				m.liveSysParts++
			}
			if p.Source == "worker_result_data" && p.Authority == wire.ContentAuthorityNone {
				m.histNoneParts++
			}
		}
	}
	for i, msg := range req.Messages {
		if m.standingIdx >= 0 && i <= m.standingIdx {
			m.proseBytes += len(msg.Content)
			continue
		}
		m.blocks = append(m.blocks, fmt.Sprintf("%d:%s/%s/%s=%dB", i, msg.Role, msg.Kind, msg.Authority, len(msg.Content)))
		if len(msg.ContentParts) > 0 {
			for _, p := range msg.ContentParts {
				if p.Authority == wire.ContentAuthoritySystem {
					m.guidanceBytes += len(p.Content)
				} else {
					m.evidenceBytes += len(p.Content)
				}
			}
			continue
		}
		if msg.Authority == wire.ContentAuthoritySystem {
			m.guidanceBytes += len(msg.Content)
		} else {
			m.evidenceBytes += len(msg.Content)
		}
	}
	sysBlocks, wireMsgs := anthropic.ProjectMessages(req.Messages, bps, false, "sess-dc06", "anthropic", "claude-sonnet-4-5")
	wireTools := anthropic.ProjectTools(req.Tools)
	schemaJSON, err := json.Marshal(wireTools)
	testutil.FailErr(t, "marshal wire tools", err)
	fullJSON, err := json.Marshal(map[string]any{"system": sysBlocks, "messages": wireMsgs, "tools": wireTools})
	testutil.FailErr(t, "marshal full wire", err)
	m.schemaBytes = len(schemaJSON)
	m.totalWire = len(fullJSON)
	m.toolNames = make([]string, 0, len(req.Tools))
	for _, tm := range req.Tools {
		m.toolNames = append(m.toolNames, tm.Name)
	}
	m.estTokens = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages)) + len(schemaJSON)/4
	m.availTokens = dc06SessionHardContextTokens - m.estTokens

	t.Logf("DC06_SESSION_FITTED branch=%s tool_use=%v tools=%d tool_names=%v prose=%d guidance=%d evidence=%d schema=%d total_wire=%d est_tokens=%d avail_tokens=%d standing_idx=%d history_idx=%d cue_idx=%d board_idx=%d cue=%q live_sys=%d hist_none=%d msgs=%d",
		branch, m.toolUse, len(req.Tools), m.toolNames, m.proseBytes, m.guidanceBytes, m.evidenceBytes, m.schemaBytes, m.totalWire, m.estTokens, m.availTokens, m.standingIdx, m.historyIdx, m.cueIdx, m.boardIdx, m.cueCode, m.liveSysParts, m.histNoneParts, len(req.Messages))
	if branch == "real_compaction" {
		t.Logf("DC06_COMPACTION_BLOCKS %s", strings.Join(m.blocks, " | "))
	}
	if branch == "ordinary_no_tools" && (len(req.Tools) != 0 || m.schemaBytes != 2) {
		t.Fatalf("ordinary_no_tools expected 0 tools and 2B schema, got tools=%d schema=%d", len(req.Tools), m.schemaBytes)
	}
	if branch == "forced_closeout" && req.ToolUse != modelcall.ToolUseForbidden {
		t.Fatalf("forced_closeout expected ToolUseForbidden, got %v", req.ToolUse)
	}
	return m
}

func seedArgs(labels ...string) map[string]any {
	rows := make([]any, 0, len(labels))
	for _, l := range labels {
		rows = append(rows, map[string]any{"label": l})
	}
	return map[string]any{"replace": rows}
}

func deliverRealWorkerKick(t *testing.T, h dc06SessionHarness, jobID, digest string, vars map[string]any) {
	t.Helper()
	h.mgr.Coordinator.Guidance.Emit(t.Context(), h.sess.ID, anchor.WorkerTaskFinished, anchor.Envelope{
		Subject:      jobID,
		WorkerDigest: digest,
		Vars:         vars,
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

func assertProgressLive(t *testing.T, h dc06SessionHarness, req modelcall.CompletionRequest, m dc06FittedMetrics, wantPending int) {
	t.Helper()
	if !slices.Contains(m.toolNames, "update_progress") || !slices.Contains(m.toolNames, "summarize") {
		t.Fatalf("expected update_progress and summarize in offered tools, got %v", m.toolNames)
	}
	sawProgressReceipt := false
	for _, msg := range req.Messages {
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.Tool == "update_progress" {
			sawProgressReceipt = true
			if msg.ToolResult.Outcome == wire.ToolResultOutcomeRejected {
				t.Fatalf("update_progress tool receipt rejected: %q", msg.ToolResult.Content)
			}
		}
	}
	if !sawProgressReceipt {
		t.Fatal("expected at least one update_progress tool receipt in fitted request")
	}
	snap, err := h.prog.Snapshot(t.Context(), h.sess.ID)
	testutil.FailErr(t, "progress.Snapshot", err)
	pending := 0
	for _, row := range snap.Rows {
		if row.State != "done" {
			pending++
		}
	}
	if pending != wantPending {
		t.Fatalf("pending progress items = %d, want %d (rows=%+v)", pending, wantPending, snap.Rows)
	}
	if m.boardIdx < 0 {
		t.Fatalf("expected live host-pack-board in fitted request, got board_idx=%d blocks=%v last=%q", m.boardIdx, m.blocks, req.Messages[len(req.Messages)-1].Content[:min(140, len(req.Messages[len(req.Messages)-1].Content))])
	}
}

func runHostContinuation(t *testing.T, h dc06SessionHarness) dc06FittedMetrics {
	t.Helper()
	_, err := h.mgr.Submissions.PromptHostTurn(t.Context(), h.sess.ID, store.PromptSubmissionOriginLoopWake, "")
	testutil.FailErr(t, "PromptHostTurn", err)
	if len(h.llm.reqs) == 0 {
		t.Fatal("no fitted request captured on host continuation")
	}
	return dc06FittedMetrics{}
}

func runDC06ProgressBranches(t *testing.T, defLimits settings.SessionLimits) map[string]dc06FittedMetrics {
	t.Helper()
	ctx := t.Context()
	out := map[string]dc06FittedMetrics{}
	run := func(name string, steps []modelcall.StreamChunk, prompt string, wantPending int, captureIdx int) {
		h := newDC06SessionHarness(t, defLimits, steps, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, prompt)
		testutil.FailErr(t, "Prompt "+name, err)
		idx := captureIdx
		if idx < 0 || idx >= len(h.llm.reqs) {
			idx = len(h.llm.reqs) - 1
		}
		req := h.llm.reqs[idx]
		m := inspectDC06Fitted(t, name, req)
		assertProgressLive(t, h, req, m, wantPending)
		out[name] = m
	}

	run("zero_pending", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Settled."},
	}, "Complete single card.", 0, 2)

	run("one_pending", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Continuing."},
	}, "Complete two cards.", 1, 2)

	run("many_pending", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2", "P3", "P4")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Continuing."},
	}, "Complete four cards.", 3, 2)

	run("plain_acknowledgement", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "summarize", Args: map[string]any{"text": "ack 1"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c3", Name: "summarize", Args: map[string]any{"text": "ack 2"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c4", Name: "summarize", Args: map[string]any{"text": "ack 3"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c5", Name: "summarize", Args: map[string]any{"text": "ack 4"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c6", Name: "summarize", Args: map[string]any{"text": "ack 5"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c7", Name: "summarize", Args: map[string]any{"text": "ack 6"}}}},
		{Content: "Acknowledged."},
	}, "Acknowledge without closing p1.", 2, 7)
	return out
}

func runDC06KickBranches(t *testing.T, defLimits settings.SessionLimits) map[string]dc06FittedMetrics {
	t.Helper()
	ctx := t.Context()
	out := map[string]dc06FittedMetrics{}

	// Live kick delivered AFTER active user intent with no intervening user/assistant boundary.
	runLiveKick := func(name, jobID, digest string, vars map[string]any) {
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Waiting for worker."},
			{Content: "Acting on worker result."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Delegate work and inspect result.")
		testutil.FailErr(t, "initial prompt "+name, err)
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, jobID, digest, vars)
		_ = runHostContinuation(t, h)
		out[name] = inspectDC06Fitted(t, name, h.llm.reqs[len(h.llm.reqs)-1])
	}

	runLiveKick("fresh_kick", "job-1", "Host worker digest: partial findings in src/a.go.", nil)
	runLiveKick("late_result", "job-late", "Host worker digest: late worker result after prior close.", nil)
	runLiveKick("current_check", "job-cur", "Host worker digest: verification current.", map[string]any{"check_state": "current"})
	runLiveKick("stale_check", "job-stale", "Host worker digest: verification stale after edit.", map[string]any{"check_state": "stale"})

	// Historical kick: user intent -> kick -> host turn -> next user prompt.
	{
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Waiting."},
			{Content: "Acted on job-1."},
			{Content: "Next turn."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Delegate work.")
		testutil.FailErr(t, "hist init", err)
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: first wave.", nil)
		_ = runHostContinuation(t, h)
		_, err = h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Continue after historical kick.")
		testutil.FailErr(t, "hist next", err)
		out["historical_kick"] = inspectDC06Fitted(t, "historical_kick", h.llm.reqs[len(h.llm.reqs)-1])
	}

	// Mixed historical + live kick: job-1 handled, then job-2 delivered live after assistant turn.
	{
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Waiting."},
			{Content: "Acted on job-1."},
			{Content: "Acting on job-2."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Delegate two waves.")
		testutil.FailErr(t, "mixed init", err)
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: first wave.", nil)
		_ = runHostContinuation(t, h)
		deliverRealWorkerKick(t, h, "job-2", "Host worker digest: second wave.", nil)
		_ = runHostContinuation(t, h)
		out["mixed_hist_live_kick"] = inspectDC06Fitted(t, "mixed_hist_live_kick", h.llm.reqs[len(h.llm.reqs)-1])
	}

	// Older result with unhandled overlay followed by a newer live result.
	{
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Waiting."},
			{Content: "Deferred overlay."},
			{Content: "Reviewing overlay and job-2."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Coordinate overlay worker.")
		testutil.FailErr(t, "overlay init", err)
		deliverRealWorkerKick(t, h, "job-ov", "Host worker digest: patch ready in overlay.", map[string]any{"overlay_pending": true})
		_ = runHostContinuation(t, h)
		deliverRealWorkerKick(t, h, "job-2", "Host worker digest: second worker finished.", nil)
		_ = runHostContinuation(t, h)
		out["older_unresolved_overlay"] = inspectDC06Fitted(t, "older_unresolved_overlay", h.llm.reqs[len(h.llm.reqs)-1])
	}
	return out
}

func runDC06LifecycleBranches(t *testing.T, defLimits settings.SessionLimits) map[string]dc06FittedMetrics {
	t.Helper()
	ctx := t.Context()
	out := map[string]dc06FittedMetrics{}

	// Ordinary no-tools vs forced closeout.
	{
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{{Content: "Summary."}}, false)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Summarize state.")
		testutil.FailErr(t, "ordinary_no_tools", err)
		out["ordinary_no_tools"] = inspectDC06Fitted(t, "ordinary_no_tools", h.llm.reqs[len(h.llm.reqs)-1])
	}
	{
		forcedLimits := defLimits
		forcedLimits.MaxIterations = 2
		h := newDC06SessionHarness(t, forcedLimits, []modelcall.StreamChunk{
			{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2", "P3")}}},
			{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
			{Content: "Forced closeout."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Run until forced closeout.")
		testutil.FailErr(t, "forced_closeout", err)
		out["forced_closeout"] = inspectDC06Fitted(t, "forced_closeout", h.llm.reqs[len(h.llm.reqs)-1])
	}

	// Real ForceCompact + History.Load + FitRequest.
	{
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: strings.Repeat("Detailed exploration log line.\n", 200)},
			{Content: "After compaction."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Initial exploration.")
		testutil.FailErr(t, "pre-compact prompt", err)
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: long exploration findings.", nil)
		_, err = h.mgr.Runner.History.ForceCompact(ctx, h.sess.ID)
		testutil.FailErr(t, "ForceCompact", err)
		_, err = h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Continue after compaction.")
		testutil.FailErr(t, "post-compact prompt", err)
		out["real_compaction"] = inspectDC06Fitted(t, "real_compaction", h.llm.reqs[len(h.llm.reqs)-1])
	}

	// Reconstructed retry (unoffered tool call -> TOOL_NOT_OFFERED -> retry turn).
	{
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{
			{ToolCalls: []wire.ToolCall{{ID: "c-bad", Name: "unoffered_tool_probe", Args: map[string]any{}}}},
			{Content: "Recovered after rejection."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Attempt unavailable tool then recover.")
		testutil.FailErr(t, "reconstructed_retry", err)
		out["reconstructed_retry"] = inspectDC06Fitted(t, "reconstructed_retry", h.llm.reqs[len(h.llm.reqs)-1])
	}

	// Tool+text note.
	{
		h := newDC06SessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Progress note beside tool call.", ToolCalls: []wire.ToolCall{{ID: "c1", Name: "summarize", Args: map[string]any{"text": "note"}}}},
			{Content: "Done."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Run tool with status note.")
		testutil.FailErr(t, "tool_and_text_note", err)
		out["tool_and_text_note"] = inspectDC06Fitted(t, "tool_and_text_note", h.llm.reqs[len(h.llm.reqs)-1])
	}
	return out
}

// TestDC06SessionFittedProviderCapture exercises the real production session
// pipeline (AssemblyEngine + promptsource.Model.Build + History.FitRequest +
// ForceCompact + DeliverPending + real bundled tool schemas + Anthropic wire
// serialization) with zero hand-assigned cache markers or mock FitRequest.
func TestDC06SessionFittedProviderCapture(t *testing.T) {
	defLimits := settings.DefaultSessionLimits()
	prog := runDC06ProgressBranches(t, defLimits)
	if prog["one_pending"].cueIdx < 0 || prog["many_pending"].cueIdx < 0 {
		t.Fatalf("expected live completion cues on one_pending (%d) and many_pending (%d)",
			prog["one_pending"].cueIdx, prog["many_pending"].cueIdx)
	}
	if prog["zero_pending"].cueIdx >= 0 || prog["plain_acknowledgement"].cueIdx >= 0 {
		t.Fatalf("expected no completion cue on zero_pending (%d) or plain_acknowledgement (%d)",
			prog["zero_pending"].cueIdx, prog["plain_acknowledgement"].cueIdx)
	}
	_ = runDC06KickBranches(t, defLimits)
	_ = runDC06LifecycleBranches(t, defLimits)
}

// TestDC06SessionHeadInvariants asserts the DC06 head-specific session-level
// invariants: completion cue before board, live kick system instruction part,
// and historical kick demotion to none-authority evidence.
func TestDC06SessionHeadInvariants(t *testing.T) {
	defLimits := settings.DefaultSessionLimits()
	prog := runDC06ProgressBranches(t, defLimits)
	for _, name := range []string{"one_pending", "many_pending"} {
		m := prog[name]
		if m.cueIdx < 0 || m.boardIdx < 0 || m.cueIdx >= m.boardIdx {
			t.Fatalf("%s: expected cue_idx < board_idx, got cue_idx=%d board_idx=%d", name, m.cueIdx, m.boardIdx)
		}
	}
	kicks := runDC06KickBranches(t, defLimits)
	if kicks["fresh_kick"].liveSysParts == 0 || kicks["fresh_kick"].histNoneParts == 0 {
		t.Fatalf("fresh_kick expected live system instruction + worker evidence parts, got live_sys=%d hist_none=%d",
			kicks["fresh_kick"].liveSysParts, kicks["fresh_kick"].histNoneParts)
	}
	if kicks["historical_kick"].liveSysParts != 0 || kicks["historical_kick"].histNoneParts == 0 {
		t.Fatalf("historical_kick expected 0 live system instruction parts and >=1 evidence part, got live_sys=%d hist_none=%d",
			kicks["historical_kick"].liveSysParts, kicks["historical_kick"].histNoneParts)
	}
	if kicks["mixed_hist_live_kick"].liveSysParts != 1 || kicks["mixed_hist_live_kick"].histNoneParts < 2 {
		t.Fatalf("mixed_hist_live_kick expected 1 live instruction + >=2 evidence parts, got live_sys=%d hist_none=%d",
			kicks["mixed_hist_live_kick"].liveSysParts, kicks["mixed_hist_live_kick"].histNoneParts)
	}
}
