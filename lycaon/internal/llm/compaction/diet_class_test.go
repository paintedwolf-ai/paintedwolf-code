package compaction_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTranscriptDietForToolSummarize(t *testing.T) {
	b := evidence.ActiveBinding()
	if got := b.TranscriptDietForTool("summarize"); got != evidence.TranscriptDietAnchorResidue {
		t.Fatalf("summarize diet = %q want anchor_residue", got)
	}
}

func TestClassifyHotToolResult(t *testing.T) {
	msgs := []compaction.ContextMessage{
		{Role: string(api.MessageRoleUser), Content: "go"},
		{Role: string(api.MessageRoleAssistant), Content: "call", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "command"}}},
		{Role: string(api.MessageRoleTool), ToolCallID: "tc1", ToolName: "command", Content: strings.Repeat("x", 8000)},
	}
	class := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: msgs,
		Binding:  evidence.ActiveBinding(),
	})
	if class.Eligibility != compaction.DietEligibilityHot {
		t.Fatalf("eligibility = %q want hot", class.Eligibility)
	}
	if !class.SkipOversizedChunk(msgs[2].Content) {
		t.Fatal("hot tool result must skip oversized chunk")
	}
}

func TestShapeBoundedReadUnderCeiling(t *testing.T) {
	page := `{"mode":"content","path":"game.py","content":"short","receipt":{"tool":"read"}}`
	msgs := []compaction.ContextMessage{
		{Role: string(api.MessageRoleUser), Content: "go"},
		{Role: string(api.MessageRoleAssistant), Content: "read"},
		{Role: string(api.MessageRoleTool), ToolName: "read", Content: page},
		{Role: string(api.MessageRoleAssistant), Content: "next"},
	}
	class := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: msgs,
		Binding:  evidence.ActiveBinding(),
	})
	if class.Strategy != evidence.TranscriptDietShapeBounded {
		t.Fatalf("strategy = %q want shape_bounded", class.Strategy)
	}
	if !class.SkipOversizedChunk(page) {
		t.Fatal("shape_bounded under ceiling must skip oversized chunk")
	}
}

func TestAnchorResidueSummarizeUnderWireCeiling(t *testing.T) {
	// Over ordinary chunk_token_threshold class sizes, under pack.wire_budget_tokens.
	substance := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		substance = append(substance, `{"path":"a.go","body":"`+strings.Repeat("zzzzzzzzzz", 80)+`"}`)
	}
	pack := `{"task":"t","pack":{"identity":[{"path":"a.go"}],"substance":[` +
		strings.Join(substance, ",") +
		`]},"anchors":[{"handle":"summarize#1"}],"selected":1,"total":1}`
	in := "[summarize#1]\n" + pack
	tokens := tokenest.EstimateDefault(in)
	if tokens < 800 {
		t.Fatalf("fixture too small vs chunk threshold: tokens=%d", tokens)
	}
	if tokens > 2400 {
		t.Fatalf("fixture must stay under wire budget: tokens=%d", tokens)
	}
	msgs := []compaction.ContextMessage{
		{Role: string(api.MessageRoleUser), Content: "go"},
		{Role: string(api.MessageRoleAssistant), Content: "sum"},
		{Role: string(api.MessageRoleTool), ToolName: "summarize", Content: in},
		{Role: string(api.MessageRoleAssistant), Content: "next"},
	}
	class := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:         2,
		Messages:      msgs,
		ForceEligible: true,
		Binding:       evidence.ActiveBinding(),
	})
	if class.Strategy != evidence.TranscriptDietAnchorResidue {
		t.Fatalf("strategy = %q want anchor_residue", class.Strategy)
	}
	if !class.SkipOversizedChunk(in) {
		t.Fatal("wire-fitted summarize must skip oversized chunk / commit spill")
	}
}

func TestScanSpillPointer(t *testing.T) {
	b := evidence.ActiveBinding()
	if got := b.TranscriptDietForTool("scan_pack"); got != evidence.TranscriptDietSpillPointer {
		t.Fatalf("scan_pack diet = %q want spill_pointer", got)
	}
	msgs := []compaction.ContextMessage{
		{Role: string(api.MessageRoleUser), Content: "go"},
		{Role: string(api.MessageRoleAssistant), Content: "scan"},
		{Role: string(api.MessageRoleTool), ToolName: "scan_pack", Content: strings.Repeat("y", 9000)},
		{Role: string(api.MessageRoleAssistant), Content: "next"},
	}
	class := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: msgs,
		Binding:  b,
	})
	if class.Strategy != evidence.TranscriptDietSpillPointer {
		t.Fatalf("strategy = %q want spill_pointer", class.Strategy)
	}
}

func TestWorkerChildEligibleForDiet(t *testing.T) {
	aged := strings.Repeat("z", 9000)
	msgs := []compaction.ContextMessage{
		{Role: string(api.MessageRoleUser), Content: "survey"},
		{Role: string(api.MessageRoleAssistant), Content: "call", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "git_diff"}}},
		{Role: string(api.MessageRoleTool), ToolCallID: "tc1", ToolName: "git_diff", Content: aged},
		{Role: string(api.MessageRoleAssistant), Content: "next"},
	}
	class := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: msgs,
		Binding:  evidence.ActiveBinding(),
	})
	if class.Eligibility != compaction.DietEligibilityEligible {
		t.Fatalf("eligibility = %q want eligible (worker children share coordinator diet)", class.Eligibility)
	}
	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg.ChunkTokenThreshold = 100
	c := compaction.NewSimpleCompactor(cfg, nil)
	out, n := c.CompactOversizedChunksOnly(t.Context(), compaction.SessionInfo{}, msgs)
	if n == 0 {
		t.Fatal("aged oversized tool result must compact for worker-shaped history")
	}
	if out[2].Content == aged {
		t.Fatal("aged tool content must shrink after chunk compact")
	}
}

func TestNewToolInheritsKindDiet(t *testing.T) {
	b := evidence.ActiveBinding()
	const tool = "mcp_inherit_summarize_diet"
	if err := b.ReplaceMCPToolDeclarations([]evidence.MCPToolDeclaration{{
		ToolName: tool, Kind: "summarize", Shape: "file_region",
	}}); err != nil {
		t.Fatalf("ReplaceMCPToolDeclarations: %v", err)
	}
	if got := b.TranscriptDietForTool(tool); got != evidence.TranscriptDietAnchorResidue {
		t.Fatalf("new tool bound to summarize kind diet = %q want anchor_residue", got)
	}
}

func makeTestLiveHostKick(id, handle string) api.Message {
	instText := strings.Repeat("Host instruction block. ", 20)
	dataText := "Worker finished, handle " + handle + ". " + strings.Repeat("Digest detail. ", 25)
	return api.Message{
		ID:         id,
		Role:       api.MessageRoleUser,
		Kind:       api.MessageKindHostKick,
		Origin:     api.MessageOriginHost,
		Visibility: api.MessageVisibilityInternal,
		Content:    instText + "\n\n" + dataText,
		ContentParts: []api.MessageContentPart{
			{
				Content:   instText,
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthoritySystem,
				TrustTier: api.ContentTrustTierTrusted,
				Source:    api.ContentSourceKickInstruction,
			},
			{
				Content:   dataText,
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierTrusted,
				Source:    api.ContentSourceWorkerResultData,
			},
		},
		Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted,
	}
}

func assertLiveKickPartsIntact(t *testing.T, label string, msg compaction.ContextMessage, handle string) {
	t.Helper()
	if len(msg.ContentParts) != 2 ||
		msg.ContentParts[0].Source != api.ContentSourceKickInstruction ||
		msg.ContentParts[0].Authority != api.ContentAuthoritySystem ||
		msg.ContentParts[1].Source != api.ContentSourceWorkerResultData ||
		msg.ContentParts[1].Authority != api.ContentAuthorityNone ||
		!strings.Contains(msg.ContentParts[1].Content, handle) {
		t.Fatalf("%s mutated live host kick parts: %+v", label, msg.ContentParts)
	}
}

func TestClassifyMessageDietPreservesLiveHostKickAcrossChunkCompaction(t *testing.T) {
	t.Parallel()
	kickAPI := makeTestLiveHostKick("kick-live-1", "result-late-1")
	kickMsg := compaction.ContextMessageFromAPI(kickAPI)

	// Surviving agent note after an undecided kick must not age it.
	noteAPI := api.Message{
		ID:      "note-1",
		Role:    api.MessageRoleAssistant,
		Kind:    api.MessageKindAgentNote,
		Content: "Working on it.",
	}
	liveWithNote := []compaction.ContextMessage{
		{ID: "u1", Role: string(api.MessageRoleUser), Content: "Complete work."},
		{ID: "a1", Role: string(api.MessageRoleAssistant), Content: "All planned work is settled."},
		kickMsg,
		compaction.ContextMessageFromAPI(noteAPI),
	}
	liveClass := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: liveWithNote,
		Binding:  evidence.ActiveBinding(),
	})
	if liveClass.Eligibility != compaction.DietEligibilityHot {
		t.Fatalf("live host kick before agent note eligibility = %q, want %q", liveClass.Eligibility, compaction.DietEligibilityHot)
	}

	// Unrelated host system guidance must not be over-shielded solely on authority.
	unrelatedHost := compaction.ContextMessageFromAPI(api.Message{
		ID:         "guidance-1",
		Role:       api.MessageRoleUser,
		Kind:       api.MessageKindCoordinatorGuidance,
		Origin:     api.MessageOriginHost,
		Visibility: api.MessageVisibilityInternal,
		Authority:  api.ContentAuthoritySystem,
		TrustTier:  api.ContentTrustTierTrusted,
		Content:    strings.Repeat("Unrelated guidance. ", 25),
	})
	unrelatedClass := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: []compaction.ContextMessage{liveWithNote[0], liveWithNote[1], unrelatedHost},
		Binding:  evidence.ActiveBinding(),
	})
	if unrelatedClass.Eligibility != compaction.DietEligibilityEligible {
		t.Fatalf("unrelated host guidance eligibility = %q, want %q", unrelatedClass.Eligibility, compaction.DietEligibilityEligible)
	}

	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg.ChunkTokenThreshold = 50
	cfg.ChunkStrategyDefault = "truncate"
	cfg.ChunkMinSavingsTokens = 100
	cfg.ChunkTargetTokens = 30
	c := compaction.NewSimpleCompactor(cfg, nil)

	out, compacted := c.CompactOversizedChunksOnly(t.Context(), compaction.SessionInfo{}, liveWithNote)
	if compacted != 0 {
		t.Fatalf("live host kick was compacted (%d chunks); must stay intact before first decision", compacted)
	}
	assertLiveKickPartsIntact(t, "CompactOversizedChunksOnly", out[2], "result-late-1")

	// Once a real assistant reply follows, the kick ages to eligible and provider
	// projection expires ContentSourceKickInstruction without elevating data.
	settledHistory := append(append([]compaction.ContextMessage(nil), liveWithNote...), compaction.ContextMessage{
		ID:      "a2",
		Role:    string(api.MessageRoleAssistant),
		Content: "Accounted for result-late-1.",
	})
	agedClass := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: settledHistory,
		Binding:  evidence.ActiveBinding(),
	})
	if agedClass.Eligibility != compaction.DietEligibilityEligible {
		t.Fatalf("post-decision host kick eligibility = %q, want %q", agedClass.Eligibility, compaction.DietEligibilityEligible)
	}

	// Two user intents with no intervening assistant age the earlier kick,
	// matching pkg/api/worker_kick_projection.go.
	twoUserIntents := []compaction.ContextMessage{
		{ID: "u1", Role: string(api.MessageRoleUser), Content: "Complete work."},
		{ID: "a1", Role: string(api.MessageRoleAssistant), Content: "All planned work is settled."},
		kickMsg,
		{ID: "u2", Role: string(api.MessageRoleUser), Content: "First follow-up."},
		{ID: "u3", Role: string(api.MessageRoleUser), Content: "Second follow-up."},
	}
	twoIntentClass := compaction.ClassifyMessageDiet(compaction.ClassifyMessageDietInput{
		Index:    2,
		Messages: twoUserIntents,
		Binding:  evidence.ActiveBinding(),
	})
	if twoIntentClass.Eligibility != compaction.DietEligibilityEligible {
		t.Fatalf("host kick before two user intents eligibility = %q, want %q", twoIntentClass.Eligibility, compaction.DietEligibilityEligible)
	}

	projected := api.FilterProviderPromptHistory([]api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "Complete work."},
		{ID: "a1", Role: api.MessageRoleAssistant, Content: "All planned work is settled."},
		kickAPI,
		{ID: "a2", Role: api.MessageRoleAssistant, Content: "Accounted for result-late-1."},
	})
	foundProjected := false
	for _, m := range projected {
		if m.ID != "kick-live-1" {
			continue
		}
		foundProjected = true
		if len(m.ContentParts) != 1 ||
			m.ContentParts[0].Source != api.ContentSourceWorkerResultData ||
			m.ContentParts[0].Authority != api.ContentAuthorityNone ||
			!strings.Contains(m.ContentParts[0].Content, "result-late-1") {
			t.Fatalf("post-decision projection must expire instruction and keep none-authority data: %+v", m.ContentParts)
		}
	}
	if !foundProjected {
		t.Fatal("post-decision projection dropped kick-live-1 entirely")
	}
}

func TestLiveHostKicksSurviveCompactionAndDeterministicFitPressure(t *testing.T) {
	t.Parallel()
	kick1 := compaction.ContextMessageFromAPI(makeTestLiveHostKick("kick-live-1", "result-late-1"))
	kick2 := compaction.ContextMessageFromAPI(makeTestLiveHostKick("kick-live-2", "result-late-2"))
	uTrigger := compaction.ContextMessage{ID: "u-trigger", Role: string(api.MessageRoleUser), Content: "Continue."}

	pressured := []compaction.ContextMessage{
		{ID: "u0", Role: string(api.MessageRoleUser), Content: strings.Repeat("Earlier exploration. ", 120)},
		{ID: "a0", Role: string(api.MessageRoleAssistant), Content: strings.Repeat("Earlier findings. ", 120)},
		{ID: "u1", Role: string(api.MessageRoleUser), Content: "Complete work."},
		{ID: "a1", Role: string(api.MessageRoleAssistant), Content: "All planned work is settled."},
		kick1,
		kick2,
		uTrigger,
	}

	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg.KeepRecentMessages = 1
	cfg.SessionMinSavingsTokens = 1
	summarizer := llmtest.Summarizer{
		Structured: compaction.SummaryFormatRequested,
		Text:       "Compacted earlier exploration.",
	}
	c := compaction.NewSimpleCompactor(cfg, summarizer)

	fullOut, report, err := c.Compact(t.Context(), compaction.SessionInfo{ID: "s-compact"}, pressured, 900)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !report.SessionCompacted || len(report.SynthesisSources) == 0 || report.TokensAfter >= report.TokensBefore {
		t.Fatalf("Compact must perform real summary work: compacted=%v sources=%d tokens=%d->%d reason=%q",
			report.SessionCompacted, len(report.SynthesisSources), report.TokensBefore, report.TokensAfter, report.Reason)
	}
	fitOut := compaction.DeterministicFitWithReserve(t.Context(), cfg, pressured, 900, 0)
	for _, tc := range []struct {
		name string
		rows []compaction.ContextMessage
	}{
		{"Compact", fullOut},
		{"DeterministicFitWithReserve", fitOut},
	} {
		pos := map[string]int{}
		seen := map[string]compaction.ContextMessage{}
		for i, m := range tc.rows {
			pos[m.ID] = i
			seen[m.ID] = m
		}
		for _, droppedID := range []string{"u0", "a0"} {
			if _, ok := seen[droppedID]; ok {
				t.Fatalf("%s must drop old history row %s", tc.name, droppedID)
			}
		}
		for _, want := range []struct{ id, handle string }{
			{"kick-live-1", "result-late-1"},
			{"kick-live-2", "result-late-2"},
		} {
			m, ok := seen[want.id]
			if !ok {
				t.Fatalf("%s dropped undecided live host kick %s", tc.name, want.id)
			}
			if m.ContextPinned {
				t.Fatalf("%s must not set sticky ContextPinned on %s", tc.name, want.id)
			}
			assertLiveKickPartsIntact(t, tc.name, m, want.handle)
		}
		if !(pos["kick-live-1"] < pos["kick-live-2"] && pos["kick-live-2"] < pos["u-trigger"]) {
			t.Fatalf("%s did not preserve original order: pos=%v", tc.name, pos)
		}
	}

	// After a real assistant reply follows, the kicks are no longer protected as live
	// and can be dropped under tight budget without sticky ContextPinned.
	afterReply := append(append([]compaction.ContextMessage(nil), pressured...),
		compaction.ContextMessage{ID: "a2", Role: string(api.MessageRoleAssistant), Content: "Handled both results."},
		compaction.ContextMessage{ID: "u2", Role: string(api.MessageRoleUser), Content: "Next task."},
	)
	agedFit := compaction.DeterministicFitWithReserve(t.Context(), cfg, afterReply, 120, 0)
	for _, m := range agedFit {
		if m.ID == "kick-live-1" || m.ID == "kick-live-2" {
			t.Fatalf("post-decision aged host kick %s must not remain pinned under tight fit", m.ID)
		}
	}
}

func TestDeterministicFitAccountsForLiveHostKickBudget(t *testing.T) {
	t.Parallel()
	kick := compaction.ContextMessageFromAPI(makeTestLiveHostKick("kick-live-1", "result-late-1"))
	intervening := compaction.ContextMessageFromAPI(api.Message{
		ID:         "big-intervening",
		Role:       api.MessageRoleUser,
		Kind:       api.MessageKindCoordinatorGuidance,
		Origin:     api.MessageOriginHost,
		Visibility: api.MessageVisibilityInternal,
		Authority:  api.ContentAuthoritySystem,
		TrustTier:  api.ContentTrustTierTrusted,
		Content:    strings.Repeat("Droppable intervening status block. ", 25),
	})
	uTrigger := compaction.ContextMessage{ID: "u-trigger", Role: string(api.MessageRoleUser), Content: "Continue."}
	rows := []compaction.ContextMessage{
		{Ord: 1, ID: "u0", Role: string(api.MessageRoleUser), Content: strings.Repeat("Earlier exploration. ", 80)},
		{Ord: 2, ID: "a0", Role: string(api.MessageRoleAssistant), Content: strings.Repeat("Earlier findings. ", 80)},
		kick,
		intervening,
		uTrigger,
	}
	rows[2].Ord = 3
	rows[3].Ord = 4
	rows[4].Ord = 5

	// Choose maxTokens so notice + kick + uTrigger fits, notice + intervening + uTrigger
	// would also fit without the kick, but notice + kick + intervening + uTrigger exceeds budget.
	noticeTokens := compaction.EstimateMessagesTokens([]compaction.ContextMessage{{
		Role:    string(api.MessageRoleSystem),
		Content: guidance.ContextTrimNotice(t.Context()),
	}})
	kickTokens := compaction.EstimateMessagesTokens([]compaction.ContextMessage{kick})
	interveningTokens := compaction.EstimateMessagesTokens([]compaction.ContextMessage{intervening})
	triggerTokens := compaction.EstimateMessagesTokens([]compaction.ContextMessage{uTrigger})
	maxTokens := noticeTokens + max(kickTokens, interveningTokens) + triggerTokens + 20
	if maxTokens >= noticeTokens+kickTokens+interveningTokens+triggerTokens {
		t.Fatalf("test setup invalid: maxTokens=%d must be < notice(%d)+kick(%d)+intervening(%d)+trigger(%d)",
			maxTokens, noticeTokens, kickTokens, interveningTokens, triggerTokens)
	}

	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg.KeepRecentMessages = 2
	cfg.ModelContextWindow = maxTokens

	fitOut := compaction.DeterministicFitWithReserve(t.Context(), cfg, rows, maxTokens, 0)
	gotTokens := compaction.EstimateMessagesTokens(fitOut)
	if gotTokens > maxTokens {
		t.Fatalf("DeterministicFitWithReserve exceeded budget: got=%d > max=%d", gotTokens, maxTokens)
	}
	pos := map[string]int{}
	for i, m := range fitOut {
		pos[m.ID] = i
	}
	for _, droppedID := range []string{"u0", "a0", "big-intervening"} {
		if _, ok := pos[droppedID]; ok {
			t.Fatalf("DeterministicFitWithReserve must drop %s to stay within budget", droppedID)
		}
	}
	kickIdx, okKick := pos["kick-live-1"]
	triggerIdx, okTrigger := pos["u-trigger"]
	if !okKick || !okTrigger || kickIdx >= triggerIdx {
		t.Fatalf("expected kick-live-1 before u-trigger in original order; pos=%v", pos)
	}
	if fitOut[kickIdx].ContextPinned {
		t.Fatal("DeterministicFitWithReserve must not set sticky ContextPinned on kick-live-1")
	}
	assertLiveKickPartsIntact(t, "DeterministicFitWithReserve", fitOut[kickIdx], "result-late-1")
}
