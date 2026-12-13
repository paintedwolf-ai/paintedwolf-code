package promptloop_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

type dc06MeasureReconciler struct{}

func (dc06MeasureReconciler) Reconciliation(string) *progress.Reconciliation         { return nil }
func (dc06MeasureReconciler) UnaccountedResults(string) []progress.UnaccountedResult { return nil }
func (dc06MeasureReconciler) AcknowledgeTx(_ context.Context, _ *sql.Tx, _, _ string, handles []string) (progress.AckOutcome, error) {
	return progress.AckOutcome{AccountedJobIDs: handles}, nil
}
func (dc06MeasureReconciler) Release(string, []string) {}

const dc06HardContextTokens = 200000

type dc06MeasureSessions struct{ sess *api.Session }

func (s dc06MeasureSessions) Get(_ context.Context, _ string) (*api.Session, error) {
	return s.sess, nil
}

type dc06MeasureTranscript struct{ msgs []api.Message }

func (m *dc06MeasureTranscript) GetMessage(_ context.Context, _, id string) (api.Message, error) {
	for _, msg := range m.msgs {
		if msg.ID == id {
			return msg, nil
		}
	}
	return api.Message{}, nil
}
func (m *dc06MeasureTranscript) GetMessages(_ context.Context, _ string) ([]api.Message, error) {
	return append([]api.Message(nil), m.msgs...), nil
}
func (m *dc06MeasureTranscript) Append(_ context.Context, _ string, rows ...api.Message) error {
	m.msgs = append(m.msgs, rows...)
	return nil
}

type dc06MeasureState struct{ st surface.ImplementSessionState }

func (s dc06MeasureState) ForSession(_ context.Context, _ *api.Session) surface.ImplementSessionState {
	return s.st
}

type dc06MeasureRounds struct {
	notices map[string]map[string]any
}

func (r dc06MeasureRounds) RoundRunning(string) bool { return false }
func (r dc06MeasureRounds) CompletionOwed(_ context.Context, _, subj string) (bool, workeroutcomes.ResultFacts, error) {
	_, ok := r.notices[subj]
	return ok, workeroutcomes.ResultFacts{}, nil
}
func (r dc06MeasureRounds) ObserveCompletion(_ context.Context, _, subj string) (workeroutcomes.CompletionObservation, error) {
	n, ok := r.notices[subj]
	return workeroutcomes.CompletionObservation{Owed: ok, HasNotice: ok, Notice: n}, nil
}

func dc06ModuleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func dc06RealTools(t *testing.T, names []string) []tools.ToolMeta {
	t.Helper()
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "LoadBundled", err)
	out := make([]tools.ToolMeta, 0, len(names))
	for _, name := range names {
		meta, ok := schemas.ToolMeta(name)
		if !ok {
			t.Fatalf("missing bundled schema for %q", name)
		}
		out = append(out, tools.ToolMeta{
			Name:        meta.Name,
			Description: meta.Description,
			ArgsSchema:  meta.ArgsSchema,
		})
	}
	return out
}

func dc06DeliverRealWorkerKick(
	t *testing.T,
	engine *prompts.FileTemplateEngine,
	reader prompts.Reader,
	st surface.ImplementSessionState,
	jobID string,
	notice map[string]any,
	digest string,
) api.Message {
	t.Helper()
	sess := &api.Session{ID: "sess-measure", AgentType: "coordinator"}
	tr := &dc06MeasureTranscript{}
	svc := guidancedelivery.New(
		dc06MeasureSessions{sess: sess},
		tr,
		tr,
		dc06MeasureState{st: st},
		dc06MeasureRounds{notices: map[string]map[string]any{jobID: notice}},
		nil,
	)
	svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) {
		return reader, nil
	})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	svc.Bind(kicks, anchor.NewBus(kicks))
	testutil.FailErr(t, "InstallAnchorRegistry", svc.InstallAnchorRegistry())
	kicks.QueueDeferred(sess.ID, "coordinator-worker-task-finished",
		kick.WithSubject(jobID),
		kick.WithWorkerDigest(digest),
	)
	testutil.FailErr(t, "DeliverPending", svc.DeliverPending(t.Context(), sess.ID))
	if len(tr.msgs) != 1 {
		t.Fatalf("expected 1 delivered kick message, got %d", len(tr.msgs))
	}
	return tr.msgs[0]
}

type dc06PackEnv struct {
	engine         *prompts.FileTemplateEngine
	reader         prompts.Reader
	realTools      []tools.ToolMeta
	corePrompt     string
	progProc       string
	turnStateBase  string
	toolNotOffered string
	kick1          api.Message
	kick2          api.Message
}

type dc06SchemaRegistry struct {
	tools.ToolRegistry
	metas []tools.ToolMeta
}

func (r dc06SchemaRegistry) ListMeta() []tools.ToolMeta { return r.metas }

func loadDC06PackEnv(t *testing.T) dc06PackEnv {
	t.Helper()
	ctx := t.Context()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: dc06ModuleRoot(t)})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	offeredNames := []string{
		"update_progress", "instruct_worker", "wait", "task",
		"worker_history", "request_tools", "ask_user", "pack_board", "promote_overlay",
	}
	realTools := dc06RealTools(t, offeredNames)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: profiles, RootCount: 1, HasGit: true, WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Plan:      toolsurface.Compile(offeredNames, nil),
		Offered:   offeredNames,
	})
	testutil.FailErr(t, "NewReader", err)
	vars, err := prompts.Vars(reader, map[string]any{"project_dir": "/repo"})
	testutil.FailErr(t, "prompts.Vars", err)
	corePrompt, err := engine.Render(ctx, "agents/coordinator-core.md", vars)
	testutil.FailErr(t, "render coordinator-core", err)
	progProc, err := engine.RenderUnit(ctx, "units/coordinator-progress-procedure.md", vars)
	testutil.FailErr(t, "render coordinator-progress-procedure", err)
	turnStateBase, err := engine.RenderInject(ctx, "turn-state", map[string]any{
		"progress_snapshot":           "- p1: done\n- p2: pending",
		"profile_has_update_progress": true,
		"profile_has_instruct_worker": true,
		"workers": []map[string]any{
			{
				"name": "scout-1", "agent": "explorer", "scope_mode": "read",
				"state": "idle", "result_handle": "r-1", "result_status": "partial",
				"result_disposition": "accounted",
			},
			{
				"name": "scout-7", "agent": "explorer", "scope_mode": "read",
				"state": "working", "reason": "parked", "parked_reason": "command: go test",
			},
		},
	})
	testutil.FailErr(t, "render turn-state", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	hints, err := guidance.LoadHintConfig(extpacks.Bundled(config.PlatformPolicy))
	testutil.FailErr(t, "LoadHintConfig", err)
	toolNotOffered, err := guidance.NewStaticRejectFormatter(hints).Format("TOOL_NOT_OFFERED", map[string]any{
		"tool": "instruct_worker", "tool_loadable": true,
		"offered_tools": "request_tools, update_progress",
		"next_steps":    `Load it with request_tools(need="instruct_worker").`,
	})
	testutil.FailErr(t, "Format TOOL_NOT_OFFERED", err)
	kick1 := dc06DeliverRealWorkerKick(t, engine, reader, surface.ImplementSessionState{WorkersInFlight: 1},
		"job-1", map[string]any{
			"worker": "scout-1", "leg_status": "partial", "result_handle": "r-1",
			"disposition": "none", "acknowledged": false, "changed": []string{"src/a.go"},
		}, "Host worker digest: checked 3 of 5 files.")
	kick2 := dc06DeliverRealWorkerKick(t, engine, reader, surface.ImplementSessionState{PendingOverlayIDs: []string{"r-2"}},
		"job-2", map[string]any{
			"worker": "scout-2", "leg_status": "complete", "result_handle": "r-2",
			"disposition": "pending", "acknowledged": false, "changed": []string{"src/b.go"},
		}, "Host worker digest: updated src/b.go.")
	return dc06PackEnv{
		engine: engine, reader: reader, realTools: realTools,
		corePrompt: corePrompt, progProc: progProc, turnStateBase: turnStateBase,
		toolNotOffered: toolNotOffered, kick1: kick1, kick2: kick2,
	}
}

func runFittedBranch(
	t *testing.T,
	env dc06PackEnv,
	branch string,
	history []api.Message,
	steps []scriptedStep,
	offered []tools.ToolMeta,
	maxIter int,
	checkCurrent bool,
) modelcall.CompletionRequest {
	t.Helper()
	h := newCompletionCueHarness(t, true, steps)
	h.checkCurrent = checkCurrent
	if maxIter > 0 {
		h.loop.Context.Deps.Limits = loopTestLimits(maxIter)
	}
	_ = h.reg.Register("update_progress", reporting.ProgressHandler(
		h.progress,
		func(_ context.Context, id string) string { return id },
		dc06MeasureReconciler{},
	))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	h.loop.Context.Deps.Tools = dc06SchemaRegistry{ToolRegistry: h.reg, metas: offered}
	h.loop.Context.Deps.HostFacts = func(_ context.Context, _ *api.Session) (prompts.HostFacts, error) {
		return prompts.HostFacts{Profiles: profiles, RootCount: 1, HasGit: true, WebSearch: true}, nil
	}
	h.loop.Context.Deps.ToolProcedures = func(_ context.Context, _ *api.Session, _ prompts.Reader) (string, error) {
		return env.progProc, nil
	}
	h.loop.Context.Deps.BuildMessages = func(ctx context.Context, sess *api.Session, hist []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		filtered := api.FilterProviderPromptHistory(hist)
		out := []api.Message{{
			ID: "sys-core", Role: api.MessageRoleSystem, Content: env.corePrompt,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem,
			TrustTier: api.ContentTrustTierTrusted, PromptCacheBreakpoint: api.PromptCacheTierStanding,
		}}
		out = append(out, filtered...)
		if len(out) > 1 {
			out[len(out)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		}
		snap, _ := h.progress.Snapshot(ctx, sess.ID)
		tsContent := env.turnStateBase
		if len(snap.Rows) > 0 {
			var sb strings.Builder
			for _, row := range snap.Rows {
				sb.WriteString("- " + row.ID + ": " + string(row.State) + "\n")
			}
			tsContent, _ = env.engine.RenderInject(ctx, "turn-state", map[string]any{
				"progress_snapshot":           strings.TrimSpace(sb.String()),
				"profile_has_update_progress": true,
				"profile_has_instruct_worker": true,
				"workers": []map[string]any{
					{
						"name": "scout-1", "agent": "explorer", "scope_mode": "read",
						"state": "idle", "result_handle": "r-1", "result_status": "partial",
						"result_disposition": "accounted",
					},
					{
						"name": "scout-7", "agent": "explorer", "scope_mode": "read",
						"state": "working", "reason": "parked", "parked_reason": "command: go test",
					},
				},
			})
		}
		out = append(out,
			api.Message{
				ID: "host-turn-state", Role: api.MessageRoleSystem, Content: tsContent,
				Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
			},
			api.Message{
				ID: "host-pack-board", Role: api.MessageRoleSystem, Content: "## Pack board (host)\nWorkers: 2",
				Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
			},
		)
		return transcript.ProjectFor(transcript.AudiencePublisher, out), nil
	}
	h.loop.Model.Deps.FitRequest = func(_ context.Context, _ *api.Session, _ []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
		return req, nil
	}
	_, err = h.loop.Run(t.Context(), promptloop.PromptRunInput{
		SessionID: h.sess.ID, Session: h.sess, History: history, ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}},
	})
	testutil.FailErr(t, "loop.Run "+branch, err)
	if len(h.llm.requests) == 0 {
		t.Fatalf("%s: no requests captured", branch)
	}
	req := h.llm.requests[len(h.llm.requests)-1]
	logFittedWireMetrics(t, branch, req)
	return req
}

func logFittedWireMetrics(t *testing.T, branch string, req modelcall.CompletionRequest) {
	t.Helper()
	var bps []providerwire.PromptCacheBreakpoint
	standingIdx, historyIdx, cueIdx, boardIdx := -1, -1, -1, -1
	cueCode := ""
	for i, m := range req.Messages {
		if m.PromptCacheBreakpoint != api.PromptCacheTierNone {
			bps = append(bps, providerwire.PromptCacheBreakpoint{Index: i, Tier: m.PromptCacheBreakpoint})
			if m.PromptCacheBreakpoint == api.PromptCacheTierStanding {
				standingIdx = i
			}
			if m.PromptCacheBreakpoint == api.PromptCacheTierHistory {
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
		n := len(m.Content)
		switch {
		case standingIdx >= 0 && i <= standingIdx:
			proseBytes += n
		case m.Authority == api.ContentAuthoritySystem:
			guidanceBytes += n
		default:
			evidenceBytes += n
		}
	}
	sysBlocks, wireMsgs := anthropic.ProjectMessages(req.Messages, bps, false, "sess-measure", "anthropic", "claude-sonnet-4-5")
	wireTools := anthropic.ProjectTools(req.Tools)
	schemaJSON, err := json.Marshal(wireTools)
	testutil.FailErr(t, "marshal wire tools", err)
	fullJSON, err := json.Marshal(map[string]any{"system": sysBlocks, "messages": wireMsgs, "tools": wireTools})
	testutil.FailErr(t, "marshal full wire", err)
	estTokens := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages)) + len(schemaJSON)/4
	availTokens := dc06HardContextTokens - estTokens
	t.Logf("DC06_FITTED branch=%s prose=%d guidance=%d evidence=%d schema=%d total_wire=%d est_tokens=%d avail_tokens=%d standing_idx=%d history_idx=%d cue_idx=%d board_idx=%d cue=%q",
		branch, proseBytes, guidanceBytes, evidenceBytes, len(schemaJSON), len(fullJSON), estTokens, availTokens, standingIdx, historyIdx, cueIdx, boardIdx, cueCode)
}

// TestDC06FittedProviderRequestCapture runs all Case F branches through real
// PromptLoop -> buildTurnRequest -> FitRequest -> provider wire serialization
// with real stock-pack templates and real bundled tool schemas.
func TestDC06FittedProviderRequestCapture(t *testing.T) {
	env := loadDC06PackEnv(t)
	userIntent := api.Message{ID: "u-1", Role: api.MessageRoleUser, Content: "Verify all 5 cards."}
	asstAck := api.Message{ID: "a-1", Role: api.MessageRoleAssistant, Content: "Acknowledged results and continuing."}
	resolvedWake := api.Message{
		ID: "wake-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Kind: api.MessageKindHostLoopWake, HostSignalID: "loop.wake", Visibility: api.MessageVisibilityInternal,
		Content: "Wait ended: all_workers_idle (satisfied)",
	}

	// 1-3: Zero, one, and many pending items with genuinely distinct progress states.
	runFittedBranch(t, env, "zero_pending", []api.Message{userIntent}, []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-s", Name: "update_progress", Args: progressSeedArgs("P1")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-d", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{content: "Settled."},
	}, env.realTools, 20, true)

	runFittedBranch(t, env, "one_pending", []api.Message{userIntent}, []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-s", Name: "update_progress", Args: progressSeedArgs("P1", "P2")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-d", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{content: "Continuing."},
	}, env.realTools, 20, true)

	runFittedBranch(t, env, "many_pending", []api.Message{userIntent}, []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-s", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3", "P4", "P5")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-d", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{content: "Continuing."},
	}, env.realTools, 20, true)

	// 4-6: Fresh kick, historical kick, mixed historical+live kick.
	runFittedBranch(t, env, "fresh_kick", []api.Message{userIntent, resolvedWake, env.kick1}, []scriptedStep{{content: "Acting."}}, env.realTools, 20, true)
	runFittedBranch(t, env, "historical_kick", []api.Message{userIntent, resolvedWake, env.kick1, asstAck}, []scriptedStep{{content: "Acting."}}, env.realTools, 20, true)
	runFittedBranch(t, env, "mixed_hist_live_kick", []api.Message{userIntent, resolvedWake, env.kick1, asstAck, env.kick2}, []scriptedStep{{content: "Acting."}}, env.realTools, 20, true)

	// 7-8: Ordinary no-tools surface vs forced closeout (distinct paths).
	runFittedBranch(t, env, "ordinary_no_tools", []api.Message{userIntent, resolvedWake, env.kick1, asstAck}, []scriptedStep{{content: "Summary."}}, nil, 20, true)
	runFittedBranch(t, env, "forced_closeout", []api.Message{userIntent}, []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-s", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-d", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{content: "Forced closeout."},
	}, env.realTools, 2, true)

	// 9-10: Compaction and reconstructed retry after TOOL_NOT_OFFERED.
	compactedSummary := api.Message{
		ID: "cmp-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Content: "Compacted summary of prior exploration rounds.",
	}
	runFittedBranch(t, env, "compaction", []api.Message{compactedSummary, userIntent, env.kick1, asstAck}, []scriptedStep{{content: "Continuing."}}, env.realTools, 20, true)
	runFittedBranch(t, env, "reconstructed_retry", []api.Message{
		userIntent,
		{ID: "rej-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, Kind: api.MessageKindCoordinatorGuidance, HostSignalID: "TOOL_NOT_OFFERED", Visibility: api.MessageVisibilityInternal, Content: env.toolNotOffered},
	}, []scriptedStep{{content: "Retrying with schema."}}, env.realTools, 20, true)

	// 11-15: Late result, tool+text note, older result w/ unhandled overlay, current vs stale check, plain ack.
	runFittedBranch(t, env, "late_result", []api.Message{userIntent, asstAck, env.kick1}, []scriptedStep{{content: "Handling late result."}}, env.realTools, 20, true)
	runFittedBranch(t, env, "tool_and_text_note", []api.Message{userIntent}, []scriptedStep{
		{content: "Status note beside tool call.", toolCalls: []api.ToolCall{{ID: "tc-r", Name: "read", Args: map[string]any{}}}},
		{content: "Done."},
	}, env.realTools, 20, true)
	runFittedBranch(t, env, "older_unhandled_overlay", []api.Message{userIntent, env.kick2, asstAck}, []scriptedStep{{content: "Reviewing overlay."}}, env.realTools, 20, true)
	runFittedBranch(t, env, "current_check", []api.Message{userIntent}, []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-s", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-v", Name: "verify", Args: map[string]any{}}}},
		{content: "Check passed."},
	}, env.realTools, 20, true)
	runFittedBranch(t, env, "stale_check", []api.Message{userIntent}, []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-s", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-v", Name: "verify", Args: map[string]any{}}}},
		{content: "Stale check ignored."},
	}, env.realTools, 20, false)
	runFittedBranch(t, env, "plain_acknowledgement", []api.Message{userIntent}, []scriptedStep{
		{toolCalls: []api.ToolCall{{ID: "tc-s", Name: "update_progress", Args: progressSeedArgs("P1", "P2", "P3")}}},
		{toolCalls: []api.ToolCall{{ID: "tc-a", Name: "update_progress", Args: map[string]any{"acknowledge_results": []any{"r1", "r2", "r3", "r4", "r5", "r6"}}}}},
		{content: "Acknowledged."},
	}, env.realTools, 20, true)
}
