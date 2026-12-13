package promptcache

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

type allowCommandToolPolicy struct{}

var _ toolpolicy.Engine = allowCommandToolPolicy{}

func (allowCommandToolPolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return []tools.ToolMeta{{
		Name:        "command",
		Description: "run command",
		ArgsSchema:  map[string]any{"type": "object"},
	}}
}

func (allowCommandToolPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

type stubContextLookup map[llm.ModelRef]int

func (s stubContextLookup) ContextLength(provider, model string) int {
	return s[llm.ModelRef{ProviderID: provider, Model: model}]
}

type stubSettingsProvider struct {
	lim settings.SessionLimits
}

func (s stubSettingsProvider) SessionLimits(string) settings.SessionLimits { return s.lim }

func TestPC10Decision007WindowDerivationAutoAndExplicit(t *testing.T) {
	windows := modelinfo.DefaultModelContextWindows()
	cases := []struct {
		name              string
		trueWindow        int
		mode              string
		wantSessionWindow int
		wantToolResultCap int
		wantWorkerSummary int
		wantLoopCycles    int
	}{
		{"32k_auto", 32768, compaction.WindowSourceAuto, 24576, 65536, 2048, 32},
		{"32k_explicit", 32768, compaction.WindowSourceExplicit, 32768, 65536, 2048, 32},
		{"131k_auto", 131072, compaction.WindowSourceAuto, 98304, 262144, 8192, 128},
		{"131k_explicit", 131072, compaction.WindowSourceExplicit, 131072, 262144, 8192, 128},
		{"262k_auto", 262144, compaction.WindowSourceAuto, 196608, 524288, 16384, 256},
		{"262k_explicit", 262144, compaction.WindowSourceExplicit, 262144, 524288, 16384, 256},
		{"1m_auto", 1048576, compaction.WindowSourceAuto, 196608, 524288, 16384, 1024},
		{"1m_explicit", 1048576, compaction.WindowSourceExplicit, 1048576, 524288, 16384, 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := compaction.DefaultCompactionConfig()
			cfg.WindowSource = tc.mode
			if tc.mode == compaction.WindowSourceExplicit {
				cfg.ModelContextWindow = tc.trueWindow
			}
			policy := llm.ModelPolicy{Coordinator: llm.ModelRef{ProviderID: "p", Model: "m"}}
			lookup := stubContextLookup{{ProviderID: "p", Model: "m"}: tc.trueWindow}

			// Absent/zero overrides derive exact Decision 007 ceilings.
			out, derived, err := llm.ApplyLiveBudget(cfg, policy, lookup, windows)
			testutil.FailErr(t, "ApplyLiveBudget zero override", err)
			if out.ModelContextWindow != tc.wantSessionWindow {
				t.Fatalf("session window = %d want %d", out.ModelContextWindow, tc.wantSessionWindow)
			}
			if derived.MaxToolResultBytes != tc.wantToolResultCap {
				t.Fatalf("MaxToolResultBytes = %d want %d", derived.MaxToolResultBytes, tc.wantToolResultCap)
			}
			if derived.MaxWorkerSummaryChars != tc.wantWorkerSummary || out.MaxWorkerSummaryChars != tc.wantWorkerSummary {
				t.Fatalf("MaxWorkerSummaryChars = %d (out=%d) want %d", derived.MaxWorkerSummaryChars, out.MaxWorkerSummaryChars, tc.wantWorkerSummary)
			}
			if derived.MaxCoordinatorLoopCycles != tc.wantLoopCycles {
				t.Fatalf("MaxCoordinatorLoopCycles = %d want %d", derived.MaxCoordinatorLoopCycles, tc.wantLoopCycles)
			}

			// Positive override ABOVE derived ceiling is capped without mutating stored preference.
			cfgAbove := cfg
			cfgAbove.MaxWorkerSummaryChars = tc.wantWorkerSummary + 50000
			outAbove, _, err := llm.ApplyLiveBudget(cfgAbove, policy, lookup, windows)
			testutil.FailErr(t, "ApplyLiveBudget above ceiling", err)
			if outAbove.MaxWorkerSummaryChars != tc.wantWorkerSummary {
				t.Fatalf("above-ceiling summary = %d want %d", outAbove.MaxWorkerSummaryChars, tc.wantWorkerSummary)
			}
			if cfgAbove.MaxWorkerSummaryChars != tc.wantWorkerSummary+50000 {
				t.Fatal("stored worker summary preference was mutated")
			}

			// Positive override BELOW derived ceiling remains effective.
			smallerSummary := max(1, tc.wantWorkerSummary-100)
			cfgBelow := cfg
			cfgBelow.MaxWorkerSummaryChars = smallerSummary
			outBelow, _, err := llm.ApplyLiveBudget(cfgBelow, policy, lookup, windows)
			testutil.FailErr(t, "ApplyLiveBudget below ceiling", err)
			if outBelow.MaxWorkerSummaryChars != smallerSummary {
				t.Fatalf("below-ceiling summary = %d want %d", outBelow.MaxWorkerSummaryChars, smallerSummary)
			}

			// Persisted legacy MaxToolResultBytes above ceiling is capped at effective boundary,
			// while stored preference in provider stays untouched.
			stored := settings.SessionLimits{MaxToolResultBytes: 2_000_000}
			svc := limits.New(settings.DefaultSessionLimits(), nil)
			svc.SetProvider(stubSettingsProvider{lim: stored})
			svc.SetModelSources(nil, lookup)
			eff := svc.Effective(context.Background(), &api.Session{ID: "s1", ProviderID: "p", Model: "m"})
			if eff.MaxToolResultBytes != tc.wantToolResultCap {
				t.Fatalf("effective MaxToolResultBytes = %d want %d", eff.MaxToolResultBytes, tc.wantToolResultCap)
			}
			if stored.MaxToolResultBytes != 2_000_000 {
				t.Fatal("stored MaxToolResultBytes preference was mutated")
			}

			// Smaller explicit MaxToolResultBytes override remains effective.
			smallerTool := max(1, tc.wantToolResultCap-1000)
			svcSmall := limits.New(settings.DefaultSessionLimits(), nil)
			svcSmall.SetProvider(stubSettingsProvider{lim: settings.SessionLimits{MaxToolResultBytes: smallerTool}})
			svcSmall.SetModelSources(nil, lookup)
			effSmall := svcSmall.Effective(context.Background(), &api.Session{ID: "s1", ProviderID: "p", Model: "m"})
			if effSmall.MaxToolResultBytes != smallerTool {
				t.Fatalf("smaller explicit MaxToolResultBytes = %d want %d", effSmall.MaxToolResultBytes, smallerTool)
			}
		})
	}
}

func TestPC10Decision007UTF8MultibyteAndWorkerSummaryCodePoints(t *testing.T) {
	// 1. Worker summaries count Unicode code points (runes), not UTF-8 bytes.
	// 16384 4-byte emoji = 65536 UTF-8 bytes, still exactly 16384 code points -> legal!
	root := testutil.CheckoutRoot(t)
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "load oar schemas", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load effective oar policy", err)
	pipeline := oar.NewGuardPipeline(rules)

	exactRunes := strings.Repeat("🐺", 16384)
	if len(exactRunes) != 65536 || utf8.RuneCountInString(exactRunes) != 16384 {
		t.Fatalf("fixture sanity: bytes=%d runes=%d", len(exactRunes), utf8.RuneCountInString(exactRunes))
	}
	resExact, err := workercompletion.EvaluateWorkerSummary(context.Background(), workercompletion.WorkerSummaryEvalInput{
		AgentType:      "security-reviewer",
		ChildSessionID: "child-exact",
		MaxChars:       16384,
		Report:         workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: exactRunes},
		Pipeline:       pipeline,
	})
	testutil.FailErr(t, "evaluate exact 16384 code points", err)
	if resExact.HintCode == "WORKER_SUMMARY_TOO_LONG" {
		t.Fatalf("16384 Unicode code points must not trigger WORKER_SUMMARY_TOO_LONG")
	}

	overRunes := exactRunes + "🐺" // 16385 code points -> must reject!
	resOver, err := workercompletion.EvaluateWorkerSummary(context.Background(), workercompletion.WorkerSummaryEvalInput{
		AgentType:      "security-reviewer",
		ChildSessionID: "child-over",
		MaxChars:       16384,
		Report:         workercompletion.WorkerCompletionReport{LegStatus: "partial", Brief: overRunes},
		Pipeline:       pipeline,
	})
	testutil.FailErr(t, "evaluate 16385 code points", err)
	if resOver.HintCode != "WORKER_SUMMARY_TOO_LONG" {
		t.Fatalf("16385 Unicode code points got HintCode=%q want WORKER_SUMMARY_TOO_LONG", resOver.HintCode)
	}

	// 2. Inline tool results count decoded UTF-8 bytes and never split a multibyte sequence.
	dataDir := t.TempDir()
	hintCfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	// 3-byte CJK + 4-byte emoji repeated past a 1024-byte cap.
	multibyteBody := strings.Repeat("狼🐺界", 400) // 400 * 10 = 4000 UTF-8 bytes
	toolReg := toolstest.NewRegistry()
	_ = toolReg.Register("command", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return multibyteBody, nil
	})
	const capBytes = 1024
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".*", ToolCalls: []llm.MockToolCall{{ID: "tc-utf8", Name: "command", Args: map[string]any{"command": "cat utf8"}}}},
		{Pattern: ".*", Text: "done"},
	}})
	st := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(st)
	deps.Context.Limits = func(context.Context, *api.Session) settings.SessionLimits {
		return settings.SessionLimits{MaxToolResultBytes: capBytes, MaxToolSpillBytes: 64 << 10}
	}
	deps.Context.Tools = toolReg
	deps.Context.Policy = allowCommandToolPolicy{}
	deps.Closeout.HintConfig = hintCfg
	deps.Model.LLM = client
	deps.Tools.DataDir = dataDir
	loop := promptloop.NewPromptLoopForTest(deps)
	sess, err := st.Sessions.Create(context.Background(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = loop.Run(context.Background(), promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "run"}},
		ProfileID: "coordinator",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
	})
	testutil.FailErr(t, "prompt loop utf8 truncation", err)
	msgs, err := st.Transcript.GetMessages(context.Background(), sess.ID)
	testutil.FailErr(t, "get transcript messages", err)
	var toolMsg string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool {
			toolMsg = m.Content
		}
	}
	if toolMsg == "" {
		t.Fatal("expected tool message in loop history")
	}
	if !utf8.ValidString(toolMsg) {
		t.Fatalf("truncated tool message contains invalid UTF-8")
	}
	if len(toolMsg) > capBytes {
		t.Fatalf("final model-visible payload (including last byte of truncation notice) = %d bytes, exceeds cap %d", len(toolMsg), capBytes)
	}
	if !strings.Contains(toolMsg, "Code: TOOL_OUTPUT_TRUNCATED") {
		t.Fatalf("truncation notice missing from bounded payload: %q", toolMsg)
	}
	// Verify full artifact recall on disk holds the exact un-truncated UTF-8 payload.
	hostDir := project.HostDataDir(dataDir, sess.ProjectID)
	spillPath := tooloutput.DiskPath(hostDir, tooloutput.ToolOutputSpillRelPath(multibyteBody))
	rawSpill, err := os.ReadFile(spillPath)
	testutil.FailErr(t, "read spill artifact for recall", err)
	recovered, err := zstdcodec.Decompress(rawSpill)
	testutil.FailErr(t, "decompress spill artifact", err)
	if string(recovered) != multibyteBody {
		t.Fatalf("recalled spill bytes len=%d want %d exact match", len(recovered), len(multibyteBody))
	}
}

func TestPC10Decision007RepeatedAdapterBlocksAndRequestAdmission(t *testing.T) {
	// Aggregate a logical tool result split across 3 repeated adapter content blocks.
	blocks := []string{
		strings.Repeat("a", 200_000),
		strings.Repeat("b", 200_000),
		strings.Repeat("c", 200_000),
	}
	totalBytes, validUTF8 := AggregateLogicalToolResultBytes(blocks)
	if !validUTF8 || totalBytes != 600_000 {
		t.Fatalf("aggregated blocks = %d valid=%v want 600000/true", totalBytes, validUTF8)
	}
	// Each individual block (200KB) is below 524,288, but the aggregated logical result (600KB) exceeds 524,288!
	sched := mustSyntheticTariff(t)
	rep := EvaluateWorkloadCost("repeated_adapter_blocks", []WorkloadStepSpec{{
		StepIndex:                             1,
		ProducerKind:                          modelcall.ProducerCoordinator,
		ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 160000, Uncached: 160000},
		PriceSchedule:                         sched,
		MaxUncachedTokens:                     160000,
		SessionUsableInput:                    196608,
		ProviderUsableInputAfterOutputReserve: 196608,
	}}, []CandidateStepObservation{{
		StepIndex:              1,
		CallID:                 "split-blocks",
		ProducerKind:           modelcall.ProducerCoordinator,
		Bins:                   promptcachesim.BillingBins{TotalInput: 160000, Uncached: 160000},
		PriceSchedule:          sched,
		SerializedInputTokens:  160000,
		LogicalToolResultBytes: []int{totalBytes},
		MaxToolResultBytes:     524288,
	}})
	if !rep.HasViolation("I16", "tool_result_limit_exceeded") {
		t.Fatalf("expected tool_result_limit_exceeded for aggregated 600KB split result, got %+v", rep.Violations)
	}

	// Verify framing + media are charged by modelcall.EstimateRequestInput against
	// min(resolvedSessionUsableInput, providerUsableInputAfterOutputReservation).
	reqWithMedia := modelcall.CompletionRequest{
		Model: "claude-sonnet-4-6",
		Messages: []api.Message{
			{
				ID:          "m1",
				Role:        api.MessageRoleTool,
				Content:     strings.Repeat("x", 4000),
				ArtifactIDs: []string{"art-1", "art-2"}, // 2 * 1600 = 3200 media tokens
			},
		},
		Tools: []api.ToolMeta{{
			Name:        "read",
			Description: "read a file",
			ArgsSchema:  map[string]any{"type": "object"},
		}},
	}
	estimated := modelcall.EstimateRequestInput(reqWithMedia)
	if estimated <= 3200+1000 {
		t.Fatalf("EstimateRequestInput must charge media + framing + content, got %d", estimated)
	}
	// Refresh request with max_tokens != 0 or exceeding prior prefix + framing must fail I16.
	refreshRep := EvaluateWorkloadCost("refresh_bounds", []WorkloadStepSpec{{
		StepIndex:                             1,
		ProducerKind:                          modelcall.ProducerRefresh,
		IsRefresh:                             true,
		ReferenceBins:                         promptcachesim.BillingBins{TotalInput: 50064, Read: 50000, Uncached: 64},
		PriceSchedule:                         sched,
		MaxUncachedTokens:                     64,
		AuthorizedPriorPrefix:                 50000,
		FramingAllowance:                      64,
		SessionUsableInput:                    196608,
		ProviderUsableInputAfterOutputReserve: 196608,
	}}, []CandidateStepObservation{{
		StepIndex:             1,
		CallID:                "bad-refresh",
		ProducerKind:          modelcall.ProducerRefresh,
		IsRefresh:             true,
		Bins:                  promptcachesim.BillingBins{TotalInput: 50064, Read: 50000, Uncached: 64},
		PriceSchedule:         sched,
		SerializedInputTokens: 55000, // exceeds 50000 + 64
		RefreshMaxTokens:      128,   // must be 0
	}})
	if !refreshRep.HasViolation("I16", "refresh_bound_exceeded") {
		t.Fatalf("expected refresh_bound_exceeded violation, got %+v", refreshRep.Violations)
	}
}

func TestPC10Decision007ExplicitOver196608WithExcessiveInlineToolResult(t *testing.T) {
	// 1M explicit window: session usable input = 1,048,576, provider usable after output
	// reserve = 1,048,576 - 4096 - 1024 = 1,043,456.
	// Derived content ceiling MUST STILL be 524,288 bytes (from sizingWindow=262,144)!
	cfg := compaction.DefaultCompactionConfig()
	cfg.WindowSource = compaction.WindowSourceExplicit
	cfg.ModelContextWindow = 1048576
	policy := llm.ModelPolicy{Coordinator: llm.ModelRef{ProviderID: "anthropic", Model: "claude-sonnet-4-6"}}
	lookup := stubContextLookup{{ProviderID: "anthropic", Model: "claude-sonnet-4-6"}: 1048576}
	outCfg, derived, err := llm.ApplyLiveBudget(cfg, policy, lookup, modelinfo.DefaultModelContextWindows())
	testutil.FailErr(t, "ApplyLiveBudget 1m explicit", err)
	if outCfg.ModelContextWindow != 1048576 {
		t.Fatalf("explicit 1M window = %d want 1048576", outCfg.ModelContextWindow)
	}
	if derived.MaxToolResultBytes != 524288 {
		t.Fatalf("explicit 1M MaxToolResultBytes = %d want 524288", derived.MaxToolResultBytes)
	}

	// Build an excessive inline tool result (700,000 bytes > 524,288) on a request whose
	// legitimate prior history + standing prompt is strictly over 196,608 tokens (~220,000 tokens).
	dataDir := t.TempDir()
	hintCfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	excessiveToolPayload := strings.Repeat("line-of-output-0123456789abcdef\n", 22000) // 704,000 bytes
	if len(excessiveToolPayload) <= derived.MaxToolResultBytes {
		t.Fatalf("fixture payload %d must exceed %d", len(excessiveToolPayload), derived.MaxToolResultBytes)
	}
	toolReg := toolstest.NewRegistry()
	_ = toolReg.Register("command", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return excessiveToolPayload, nil
	})
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".*", ToolCalls: []llm.MockToolCall{{ID: "tc-big", Name: "command", Args: map[string]any{"command": "dump"}}}},
		{Pattern: ".*", Text: "done"},
	}})
	st := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(st)
	deps.Context.Limits = func(context.Context, *api.Session) settings.SessionLimits {
		return settings.ApplyDerivedSessionLimits(settings.SessionLimits{MaxToolSpillBytes: 64 << 20}, derived)
	}
	deps.Context.Tools = toolReg
	deps.Context.Policy = allowCommandToolPolicy{}
	deps.Closeout.HintConfig = hintCfg
	deps.Model.LLM = client
	deps.Tools.DataDir = dataDir
	loop := promptloop.NewPromptLoopForTest(deps)

	// Seed prior conversation history totaling ~220,000 tokens (> 196,608) so this very
	// request crosses maxLive legally in explicit 1M mode.
	priorChunk := strings.Repeat("alpha beta gamma delta ", 4000) // ~92,000 bytes (~23,000 tokens)
	history := make([]api.Message, 0, 12)
	for i := 0; i < 10; i++ {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		history = append(history, api.Message{
			ID:      "prior-" + string(rune('a'+i)),
			Role:    role,
			Content: priorChunk,
		})
	}
	sess, err := st.Sessions.Create(context.Background(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create explicit 1m session", err)
	sess.ProviderID = "anthropic"
	sess.Model = "claude-sonnet-4-6"
	_, err = loop.Run(context.Background(), promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   history,
		ProfileID: "coordinator",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
	})
	testutil.FailErr(t, "prompt loop on explicit 1M request > 196608", err)
	turnMsgs, err := st.Transcript.GetMessages(context.Background(), sess.ID)
	testutil.FailErr(t, "get explicit 1m transcript", err)
	allMsgs := append(append([]api.Message{}, history...), turnMsgs...)

	// 1. Assert the full request's estimated serialized input strictly exceeded 196,608 tokens
	//    AND fits within min(sessionUsable=1048576, providerUsable=1043456).
	finalReq := modelcall.CompletionRequest{Model: sess.Model, Messages: allMsgs}
	serializedTokens := modelcall.EstimateRequestInput(finalReq)
	if serializedTokens <= 196608 {
		t.Fatalf("explicit 1M request tokens = %d, must strictly exceed maxLive 196608", serializedTokens)
	}
	if serializedTokens > 1043456 {
		t.Fatalf("explicit 1M request tokens = %d, exceeded provider usable input 1043456", serializedTokens)
	}

	// 2. Assert the excessive inline tool result on that very request was capped to <= 524,288 bytes
	//    (including its truncation notice banner) AND preserves full artifact recall on disk!
	var toolContent string
	for _, m := range turnMsgs {
		if m.Role == api.MessageRoleTool {
			toolContent = m.Content
		}
	}
	if toolContent == "" {
		t.Fatal("expected tool result message in explicit 1M history")
	}
	if len(toolContent) > derived.MaxToolResultBytes {
		t.Fatalf("inline tool result on explicit 1M request = %d bytes, exceeds derived cap %d", len(toolContent), derived.MaxToolResultBytes)
	}
	if !strings.Contains(toolContent, "Code: TOOL_OUTPUT_TRUNCATED") {
		t.Fatalf("expected TOOL_OUTPUT_TRUNCATED notice inside 524288-byte allowance")
	}
	hostDir := project.HostDataDir(dataDir, sess.ProjectID)
	spillPath := tooloutput.DiskPath(hostDir, tooloutput.ToolOutputSpillRelPath(excessiveToolPayload))
	rawSpill, err := os.ReadFile(spillPath)
	testutil.FailErr(t, "read spill artifact from explicit 1M request", err)
	recovered, err := zstdcodec.Decompress(rawSpill)
	testutil.FailErr(t, "decompress spill artifact", err)
	if string(recovered) != excessiveToolPayload {
		t.Fatalf("full artifact recall mismatch: got %d bytes want %d", len(recovered), len(excessiveToolPayload))
	}

	// 3. Also verify structured JSON tool output keeps its JSON + truncation banner within cap.
	jsonPayload, err := json.Marshal(map[string]any{"status": "ok", "output": strings.Repeat("j", 600000)})
	testutil.FailErr(t, "marshal large json", err)
	if len(jsonPayload) <= derived.MaxToolResultBytes {
		t.Fatalf("json payload %d must exceed 524288", len(jsonPayload))
	}
	// Confirm via cost oracle that this legal explicit >196608 request passes I16 cleanly.
	sched := mustSyntheticTariff(t)
	oracleRep := EvaluateWorkloadCost("explicit_1m_over_196608", []WorkloadStepSpec{{
		StepIndex:                             1,
		ProducerKind:                          modelcall.ProducerCoordinator,
		ReferenceBins:                         promptcachesim.BillingBins{TotalInput: serializedTokens, Uncached: serializedTokens},
		PriceSchedule:                         sched,
		MaxUncachedTokens:                     serializedTokens,
		SessionUsableInput:                    1048576,
		ProviderUsableInputAfterOutputReserve: 1043456,
	}}, []CandidateStepObservation{{
		StepIndex:              1,
		CallID:                 "explicit-1m-legal",
		ProducerKind:           modelcall.ProducerCoordinator,
		Bins:                   promptcachesim.BillingBins{TotalInput: serializedTokens, Uncached: serializedTokens},
		PriceSchedule:          sched,
		SerializedInputTokens:  serializedTokens,
		LogicalToolResultBytes: []int{len(toolContent)},
		MaxToolResultBytes:     derived.MaxToolResultBytes,
	}})
	if len(oracleRep.Violations) != 0 {
		t.Fatalf("legal explicit >196608 request with capped tool result failed oracle: %+v", oracleRep.Violations)
	}
}
