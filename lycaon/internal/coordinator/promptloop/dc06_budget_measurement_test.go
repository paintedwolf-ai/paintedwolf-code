package promptloop_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	return api.Message{}, fmt.Errorf("not found")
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
	bus := anchor.NewBus(kicks)
	svc.Bind(kicks, bus)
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

func dc06SerializeAndLog(t *testing.T, branch string, req modelcall.CompletionRequest) {
	t.Helper()
	projected := transcript.ProjectFor(transcript.AudiencePublisher, req.Messages)
	var bps []providerwire.PromptCacheBreakpoint
	standingIdx, historyIdx := -1, -1
	for i, m := range projected {
		if m.PromptCacheBreakpoint != api.PromptCacheTierNone {
			bps = append(bps, providerwire.PromptCacheBreakpoint{Index: i, Tier: m.PromptCacheBreakpoint})
			if m.PromptCacheBreakpoint == api.PromptCacheTierStanding {
				standingIdx = i
			}
			if m.PromptCacheBreakpoint == api.PromptCacheTierHistory {
				historyIdx = i
			}
		}
	}
	proseBytes, dynamicBytes := 0, 0
	for i, m := range projected {
		n := len(m.Content)
		if standingIdx >= 0 && i <= standingIdx {
			proseBytes += n
		} else {
			dynamicBytes += n
		}
	}
	sysBlocks, wireMsgs := anthropic.ProjectMessages(projected, bps, false, "sess-measure", "anthropic", "claude-sonnet-4-5")
	wireTools := anthropic.ProjectTools(req.Tools)
	schemaJSON, err := json.Marshal(wireTools)
	testutil.FailErr(t, "marshal wire tools", err)
	fullJSON, err := json.Marshal(map[string]any{
		"system":   sysBlocks,
		"messages": wireMsgs,
		"tools":    wireTools,
	})
	testutil.FailErr(t, "marshal full wire request", err)
	estTokens := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(projected))
	t.Logf("DC06_MEASURE branch=%s prose=%d dynamic=%d schema=%d total_wire=%d est_tokens=%d standing_idx=%d history_idx=%d msg_count=%d",
		branch, proseBytes, dynamicBytes, len(schemaJSON), len(fullJSON), estTokens, standingIdx, historyIdx, len(projected))
}

type dc06MeasureFixture struct {
	standing       []api.Message
	turnState      api.Message
	board          api.Message
	realTools      []tools.ToolMeta
	outcomeCue     string
	finalCue       string
	toolNotOffered string
	kick1          api.Message
	kick2          api.Message
}

func buildDC06MeasureFixture(t *testing.T) dc06MeasureFixture {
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
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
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
	turnState, err := engine.RenderInject(ctx, "turn-state", map[string]any{
		"progress_snapshot":           "- p1: done\n- p2: pending\n- p3: pending",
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

	h := newCompletionCueHarness(t, true, []scriptedStep{{content: "ok"}})
	outcomeCue, _ := h.hintRules.RenderHint(completioncue.CodeOutcomeCoverage)
	finalCue, _ := h.hintRules.RenderHint(completioncue.CodeFinalItemCoverage)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	hints, err := guidance.LoadHintConfig(extpacks.Bundled(config.PlatformPolicy))
	testutil.FailErr(t, "LoadHintConfig", err)
	toolNotOffered, err := guidance.NewStaticRejectFormatter(hints).Format("TOOL_NOT_OFFERED", map[string]any{
		"tool":          "instruct_worker",
		"tool_loadable": true,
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

	return dc06MeasureFixture{
		standing: []api.Message{
			{
				ID: "sys-core", Role: api.MessageRoleSystem, Content: corePrompt,
				Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
			},
			{
				ID: "host-tool-procedures", Role: api.MessageRoleSystem, Content: progProc,
				Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			},
		},
		turnState: api.Message{
			ID: "host-turn-state", Role: api.MessageRoleSystem, Content: turnState,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		},
		board: api.Message{
			ID: "host-pack-board", Role: api.MessageRoleSystem, Content: "## Pack board (host)\nWorkers: 2",
			Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		},
		realTools:      realTools,
		outcomeCue:     outcomeCue,
		finalCue:       finalCue,
		toolNotOffered: toolNotOffered,
		kick1:          kick1,
		kick2:          kick2,
	}
}

// TestDC06RealPackFittedRequestMeasurements builds actual stock-pack prompts,
// real bundled tool schemas, and real Anthropic wire serializations across all
// Case F branches so baseline and head can be compared apples-to-apples.
func TestDC06RealPackFittedRequestMeasurements(t *testing.T) {
	fx := buildDC06MeasureFixture(t)
	resolvedWake := api.Message{
		ID: "wake-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Kind: api.MessageKindHostLoopWake, HostSignalID: "loop.wake", Visibility: api.MessageVisibilityInternal,
		Content: "Wait ended: all_workers_idle (satisfied)",
	}
	userIntent := api.Message{ID: "u-1", Role: api.MessageRoleUser, Content: "Verify all 5 cards."}
	asstAck := api.Message{ID: "a-1", Role: api.MessageRoleAssistant, Content: "Acknowledged results and continuing."}

	buildReq := func(rawHistory []api.Message, cueCode, cueText string, reqTools []tools.ToolMeta, toolUse modelcall.ToolUse) modelcall.CompletionRequest {
		hist := api.FilterProviderPromptHistory(rawHistory)
		msgs := append([]api.Message(nil), fx.standing...)
		msgs = append(msgs, hist...)
		msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		msgs = append(msgs, fx.turnState)
		if cueCode != "" && strings.TrimSpace(cueText) != "" {
			msgs = append(msgs, api.Message{
				ID: "host-plan-completion-cue", Role: api.MessageRoleSystem, Content: cueText,
				Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem,
				TrustTier: api.ContentTrustTierTrusted, HostSignalID: cueCode,
			})
		}
		msgs = append(msgs, fx.board)
		return modelcall.CompletionRequest{Messages: msgs, Tools: reqTools, ToolUse: toolUse}
	}

	dc06SerializeAndLog(t, "zero_pending_settled", buildReq([]api.Message{userIntent, asstAck}, "", "", fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "one_pending_final_cue", buildReq([]api.Message{userIntent, asstAck}, completioncue.CodeFinalItemCoverage, fx.finalCue, fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "many_pending_outcome_cue", buildReq([]api.Message{userIntent, asstAck}, completioncue.CodeOutcomeCoverage, fx.outcomeCue, fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "fresh_worker_kick", buildReq([]api.Message{userIntent, resolvedWake, fx.kick1}, "", "", fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "historical_worker_kick", buildReq([]api.Message{userIntent, resolvedWake, fx.kick1, asstAck}, "", "", fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "mixed_historical_and_live", buildReq([]api.Message{userIntent, resolvedWake, fx.kick1, asstAck, fx.kick2}, "", "", fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "compaction_and_retry", buildReq([]api.Message{
		{ID: "cmp-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Content: "Compacted summary of prior turns."},
		userIntent,
		{ID: "rej-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, Kind: api.MessageKindCoordinatorGuidance, HostSignalID: "TOOL_NOT_OFFERED", Visibility: api.MessageVisibilityInternal, Content: fx.toolNotOffered},
	}, "", "", fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "late_result_unhandled_overlay", buildReq([]api.Message{userIntent, fx.kick2, asstAck}, "", "", fx.realTools, modelcall.ToolUseAllowed))
	dc06SerializeAndLog(t, "forced_closeout_no_tools", buildReq([]api.Message{userIntent, resolvedWake, fx.kick1, asstAck}, "", "", nil, modelcall.ToolUseForbidden))
}
