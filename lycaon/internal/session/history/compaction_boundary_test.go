package history

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

func boundaryTestConfig(t *testing.T) compaction.CompactionConfig {
	cfg := compaction.DefaultCompactionConfig()
	cfg.KeepRecentMessages = 8
	return limitstest.Budget(t, cfg, limitstest.Window{Tokens: 8192, HardCeilingPct: 85, TargetPct: 24})
}

var boundaryBody = strings.Repeat("observed file content and verification detail. ", 8)

func seedBoundaryRows(t *testing.T, sqlStore *store.Repositories, sessionID string, rows []api.Message) []api.Message {
	t.Helper()
	testutil.FailErr(t, "append boundary rows", sqlStore.Transcript.AppendMessages(t.Context(), sessionID, rows...))
	canonical, err := sqlStore.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "read canonical rows", err)
	return canonical
}

func assertNoDuplicateOrds(t *testing.T, rows []api.Message) {
	t.Helper()
	seen := make(map[int64]string, len(rows))
	for _, r := range rows {
		if r.Ord <= 0 {
			continue
		}
		if prev, dup := seen[r.Ord]; dup {
			t.Fatalf("duplicate canonical ord %d (first=%s second=%s)", r.Ord, prev, r.ID)
		}
		seen[r.Ord] = r.ID
	}
}

func TestCompactionPageBoundaryDefersSplitToolCallPair(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)
	svc, sqlStore, sess := newTurnSession(t, cfg)
	// 1 before + 1 opener + 126 pairs (ord 1..254) + boundary-ok (ord 255)
	// + split pair (ord 256 asst, ord 257 tool) + 10 more pairs.
	// bounds.maxRows == UncompactedLimit (256), so page 1 cuts right after ord 256.
	rows := []api.Message{
		{ID: "before", Role: api.MessageRoleAssistant, Content: boundaryBody},
		{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Implement feature"},
	}
	for i := range 126 {
		rows = append(rows, turnExchange(i, boundaryBody)...)
	}
	rows = append(rows, api.Message{ID: "boundary-ok", Role: api.MessageRoleAssistant, Content: "checkpoint note"})
	rows = append(rows, turnExchange(126, boundaryBody)...)
	for i := 127; i < 137; i++ {
		rows = append(rows, turnExchange(i, boundaryBody)...)
	}
	canonical := seedBoundaryRows(t, sqlStore, sess.ID, rows)
	if canonical[254].ID != "boundary-ok" || canonical[255].ID != "assistant-126" || canonical[256].ID != "result-126" {
		t.Fatalf("unexpected layout: 255=%s 256=%s 257=%s", canonical[254].ID, canonical[255].ID, canonical[256].ID)
	}

	sc := svc.Compactor.(*compaction.SimpleCompactor)
	hasMore, wrote, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	if !wrote || !hasMore {
		t.Fatalf("pass 1: hasMore=%v wrote=%v, want true, true", hasMore, wrote)
	}
	view1, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get view gen 1", err)
	if !ok {
		t.Fatal("expected gen 1 compaction view")
	}
	wantBoundary := canonical[254]
	if view1.CoveredThroughOrd != wantBoundary.Ord || view1.CoveredThroughID != wantBoundary.ID || view1.SourceSeq != wantBoundary.Seq {
		t.Fatalf("gen 1 boundary = (ord=%d id=%s seq=%d), want (ord=%d id=%s seq=%d)",
			view1.CoveredThroughOrd, view1.CoveredThroughID, view1.SourceSeq,
			wantBoundary.Ord, wantBoundary.ID, wantBoundary.Seq)
	}

	proj1 := loadProjected(t, svc, sess)
	assertPairedExchanges(t, proj1)
	assertNoDuplicateOrds(t, proj1)
	if countID(proj1, "assistant-126") != 1 || countID(proj1, "result-126") != 1 {
		t.Fatalf("split pair missing after gen 1: asst=%d tool=%d", countID(proj1, "assistant-126"), countID(proj1, "result-126"))
	}

	_, wrote2, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	if !wrote2 {
		t.Fatal("expected pass 2 to publish gen 2")
	}
	view2, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get view gen 2", err)
	if !ok || view2.CoveredThroughOrd < canonical[256].Ord {
		t.Fatalf("gen 2 coveredThroughOrd=%d, want >= %d", view2.CoveredThroughOrd, canonical[256].Ord)
	}
	if countID(view2.Messages, "assistant-126") != 1 || countID(view2.Messages, "result-126") != 1 {
		t.Fatalf("gen 2 view missing split pair: asst=%d tool=%d", countID(view2.Messages, "assistant-126"), countID(view2.Messages, "result-126"))
	}
	proj2 := loadProjected(t, svc, sess)
	assertPairedExchanges(t, proj2)
	assertNoDuplicateOrds(t, proj2)
	if countID(proj2, "assistant-126") != 1 || countID(proj2, "result-126") != 1 {
		t.Fatalf("split pair missing after gen 2 reload: asst=%d tool=%d", countID(proj2, "assistant-126"), countID(proj2, "result-126"))
	}
}

func TestCompactionPageBoundaryDefersSplitParallelToolGroup(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)
	svc, sqlStore, sess := newTurnSession(t, cfg)
	// ord 1..254: before + opener + 126 pairs.
	// ord 255: par-asst [call-par-a, call-par-b], ord 256: par-res-a, ord 257: par-res-b.
	rows := []api.Message{
		{ID: "before", Role: api.MessageRoleAssistant, Content: boundaryBody},
		{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Parallel tools"},
	}
	for i := range 126 {
		rows = append(rows, turnExchange(i, boundaryBody)...)
	}
	rows = append(rows,
		api.Message{ID: "par-asst", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "call-par-a", Name: "read"},
			{ID: "call-par-b", Name: "read"},
		}},
		api.Message{ID: "par-res-a", Role: api.MessageRoleTool, Content: boundaryBody, ToolResult: &api.ToolResult{
			Tool: "read", ToolCallID: "call-par-a", AssistantMessageID: "par-asst", Content: boundaryBody, Outcome: api.ToolResultOutcomeCompleted}},
		api.Message{ID: "par-res-b", Role: api.MessageRoleTool, Content: boundaryBody, ToolResult: &api.ToolResult{
			Tool: "read", ToolCallID: "call-par-b", AssistantMessageID: "par-asst", Content: boundaryBody, Outcome: api.ToolResultOutcomeCompleted}},
	)
	for i := 127; i < 135; i++ {
		rows = append(rows, turnExchange(i, boundaryBody)...)
	}
	canonical := seedBoundaryRows(t, sqlStore, sess.ID, rows)

	sc := svc.Compactor.(*compaction.SimpleCompactor)
	hasMore, wrote, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	if !wrote || !hasMore {
		t.Fatalf("pass 1: hasMore=%v wrote=%v, want true, true", hasMore, wrote)
	}
	view1, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get view gen 1", err)
	if !ok {
		t.Fatal("expected gen 1 compaction view")
	}
	wantBoundary := canonical[253]
	if view1.CoveredThroughOrd != wantBoundary.Ord || view1.CoveredThroughID != wantBoundary.ID || view1.SourceSeq != wantBoundary.Seq {
		t.Fatalf("gen 1 boundary = (ord=%d id=%s seq=%d), want (ord=%d id=%s seq=%d)",
			view1.CoveredThroughOrd, view1.CoveredThroughID, view1.SourceSeq,
			wantBoundary.Ord, wantBoundary.ID, wantBoundary.Seq)
	}

	proj1 := loadProjected(t, svc, sess)
	assertPairedExchanges(t, proj1)
	assertNoDuplicateOrds(t, proj1)
	if countID(proj1, "par-asst") != 1 || countID(proj1, "par-res-a") != 1 || countID(proj1, "par-res-b") != 1 {
		t.Fatalf("parallel group missing after gen 1: asst=%d a=%d b=%d",
			countID(proj1, "par-asst"), countID(proj1, "par-res-a"), countID(proj1, "par-res-b"))
	}

	_, wrote2, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	if !wrote2 {
		t.Fatal("expected pass 2 to publish gen 2")
	}
	view2, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get view gen 2", err)
	if !ok {
		t.Fatal("expected gen 2 view")
	}
	asstIdx := indexOfID(view2.Messages, "par-asst")
	if asstIdx < 0 || len(view2.Messages[asstIdx].ToolCalls) != 2 {
		t.Fatalf("gen 2 par-asst idx=%d, want 2 intact calls", asstIdx)
	}
	if countID(view2.Messages, "par-res-a") != 1 || countID(view2.Messages, "par-res-b") != 1 {
		t.Fatalf("gen 2 missing parallel results: a=%d b=%d", countID(view2.Messages, "par-res-a"), countID(view2.Messages, "par-res-b"))
	}
}

func TestCompactionFirstGroupSpanningWholePageCompletesAndTerminates(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)
	svc, sqlStore, sess := newTurnSession(t, cfg)
	// Seed a prior settled prefix + gen=1 view, then append a single wide parallel
	// tool-call group (260 calls > UncompactedLimit=256) so suffix[0] on the next
	// compaction page spans past bounds.maxRows.
	prefix := []api.Message{
		{ID: "before", Role: api.MessageRoleAssistant, Content: boundaryBody},
		{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Run wide tool fanout"},
	}
	for i := range 20 {
		prefix = append(prefix, turnExchange(i, boundaryBody)...)
	}
	prefixCanon := seedBoundaryRows(t, sqlStore, sess.ID, prefix)
	lastPrefix := prefixCanon[len(prefixCanon)-1]
	testutil.FailErr(t, "put gen 1 view", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: lastPrefix.Ord, CoveredThroughID: lastPrefix.ID, SourceSeq: lastPrefix.Seq,
		Messages: append([]api.Message{
			{ID: "checkpoint", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, CompactionCheckpoint: true, Content: "checkpoint"},
			{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "summary"}}},
		}, prefixCanon[1:]...),
		Continuation: &messageview.Continuation{
			Format: messageview.ContinuationFormat, ThroughOrd: 1, SummaryThroughOrd: 1, Window: 8192, Reason: "summarized",
		},
	}))
	sess.CompactionGeneration = 1

	const parallelCount = 260
	calls := make([]api.ToolCall, parallelCount)
	wide := make([]api.Message, 0, parallelCount+1)
	for i := range parallelCount {
		calls[i] = api.ToolCall{ID: fmt.Sprintf("wide-%03d", i), Name: "read"}
	}
	wide = append(wide, api.Message{ID: "wide-asst", Role: api.MessageRoleAssistant, ToolCalls: calls})
	for i := range parallelCount {
		wide = append(wide, api.Message{
			ID: fmt.Sprintf("wide-res-%03d", i), Role: api.MessageRoleTool, Content: "ok",
			ToolResult: &api.ToolResult{Tool: "read", ToolCallID: calls[i].ID, AssistantMessageID: "wide-asst", Content: "ok", Outcome: api.ToolResultOutcomeCompleted},
		})
	}
	canonical := seedBoundaryRows(t, sqlStore, sess.ID, wide)

	svc.runBackgroundCompaction(t.Context(), sess.ID)
	view, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get wide group view", err)
	if !ok || view.Generation < 2 {
		t.Fatalf("expected gen >= 2 view after wide first group compaction, got ok=%v gen=%d", ok, view.Generation)
	}
	if view.CoveredThroughOrd != canonical[len(canonical)-1].Ord {
		t.Fatalf("coveredThroughOrd=%d, want %d", view.CoveredThroughOrd, canonical[len(canonical)-1].Ord)
	}
	wIdx := indexOfID(view.Messages, "wide-asst")
	if wIdx < 0 || len(view.Messages[wIdx].ToolCalls) != parallelCount {
		t.Fatalf("wide-asst in published view idx=%d, want %d intact calls", wIdx, parallelCount)
	}
	proj := loadProjected(t, svc, sess)
	assertPairedExchanges(t, proj)
	assertNoDuplicateOrds(t, proj)

	// In-flight first group (no results yet, hasMore=false) must NOT advance watermark or retry.
	svc2, sqlStore2, sess2 := newTurnSession(t, cfg)
	seedBoundaryRows(t, sqlStore2, sess2.ID, []api.Message{
		{ID: "inflight-asst", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "pending-1", Name: "read"}}},
	})
	sc2 := svc2.Compactor.(*compaction.SimpleCompactor)
	hasMore, wrote, _ := svc2.runBackgroundCompactionPage(t.Context(), sess2.ID, sc2)
	if hasMore || wrote {
		t.Fatalf("in-flight first group: hasMore=%v wrote=%v, want false, false", hasMore, wrote)
	}
	if _, ok, _ := sqlStore2.Compaction.GetCompactionView(t.Context(), sess2.ID); ok {
		t.Fatal("in-flight first group must not publish a view advancing over an unanswered call")
	}
}

func TestCompactionFirstGroupBoundedReadAndAbandonedCall(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)

	// 1. Unanswered tool call followed by excess internal rows exceeding aggregate cap:
	// must stop safely without advancing coverage or scheduling a tight retry.
	svc, sqlStore, sess := newTurnSession(t, cfg)
	excess := make([]api.Message, 0, UncompactedLimit*2+20)
	excess = append(excess, api.Message{
		ID: "unanswered-asst", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "never-arrives", Name: "read"}},
	})
	for i := range UncompactedLimit*2 + 10 {
		excess = append(excess, api.Message{
			ID: fmt.Sprintf("internal-%03d", i), Role: api.MessageRoleSystem,
			Kind: api.MessageKindIndexWarming, Visibility: api.MessageVisibilityInternal, Content: "internal telemetry",
		})
	}
	seedBoundaryRows(t, sqlStore, sess.ID, excess)
	sc := svc.Compactor.(*compaction.SimpleCompactor)
	hasMore, wrote, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	if hasMore || wrote {
		t.Fatalf("excess internal rows: hasMore=%v wrote=%v, want false, false", hasMore, wrote)
	}
	if _, ok, _ := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID); ok {
		t.Fatal("excess internal rows must not publish partial coverage over unanswered call")
	}

	// 2. Abandoned tool call followed by a subsequent prompt row beyond the first page:
	// completeFirstToolGroup includes the closing prompt row so CoveredThroughOrd
	// matches a surviving prompt row rather than a dropped assistant call.
	svc2, sqlStore2, sess2 := newTurnSession(t, cfg)
	abandoned := make([]api.Message, 0, UncompactedLimit+5)
	abandoned = append(abandoned, api.Message{
		ID: "abandoned-asst", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "abandoned-call", Name: "read"}},
	})
	for i := range UncompactedLimit {
		abandoned = append(abandoned, api.Message{
			ID: fmt.Sprintf("sys-%03d", i), Role: api.MessageRoleSystem,
			Kind: api.MessageKindIndexWarming, Visibility: api.MessageVisibilityInternal, Content: "internal",
		})
	}
	abandoned = append(abandoned, api.Message{
		ID: "closing-user", Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, Content: "Never mind, proceed",
	})
	canonical := seedBoundaryRows(t, sqlStore2, sess2.ID, abandoned)
	reader2 := compactionReader{transcript: svc2.transcriptStore, compaction: svc2.compactionStore}
	orig, coveredOrd, coveredID, _, _, err := reader2.loadPage(t.Context(), sess2, requireHistoryBudget(t, svc2, sess2), false)
	testutil.FailErr(t, "load abandoned page", err)
	closing := canonical[len(canonical)-1]
	if coveredOrd != closing.Ord || coveredID != closing.ID {
		t.Fatalf("abandoned page boundary = (%d,%s), want closing prompt row (%d,%s)", coveredOrd, coveredID, closing.Ord, closing.ID)
	}
	filtered := api.FilterPromptHistory(orig)
	if len(filtered) == 0 || filtered[len(filtered)-1].Ord != coveredOrd {
		t.Fatalf("filtered prompt tail must end at coveredOrd=%d, got len=%d", coveredOrd, len(filtered))
	}
}

func TestCompactionAbandonedFirstGroupFollowedBySecondToolGroupOrUnsettledDraft(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)

	seedAbandonedPrefix := func(t *testing.T, sqlStore *store.Repositories, sessionID string, tail []api.Message) []api.Message {
		t.Helper()
		rows := make([]api.Message, 0, UncompactedLimit+1+len(tail))
		rows = append(rows, api.Message{
			ID: "abandoned-asst", Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "abandoned-c1", Name: "read"}},
		})
		for i := range UncompactedLimit {
			rows = append(rows, api.Message{
				ID: fmt.Sprintf("sys-%03d", i), Role: api.MessageRoleSystem,
				Kind: api.MessageKindIndexWarming, Visibility: api.MessageVisibilityInternal, Content: "internal",
			})
		}
		rows = append(rows, tail...)
		return seedBoundaryRows(t, sqlStore, sessionID, rows)
	}

	// 1. Next assistant starts a second tool-call group whose result is right after it:
	// completeFirstToolGroup must extend through the second group's tool result (never stop on the bare assistant).
	t.Run("second_tool_group_completes_within_budget", func(t *testing.T) {
		svc, sqlStore, sess := newTurnSession(t, cfg)
		canonical := seedAbandonedPrefix(t, sqlStore, sess.ID, []api.Message{
			{ID: "second-asst", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "second-c2", Name: "read"}}},
			{ID: "second-res", Role: api.MessageRoleTool, Content: "res-c2", ToolResult: &api.ToolResult{
				Tool: "read", ToolCallID: "second-c2", AssistantMessageID: "second-asst", Content: "res-c2", Outcome: api.ToolResultOutcomeCompleted}},
		})
		reader := compactionReader{transcript: svc.transcriptStore, compaction: svc.compactionStore}
		orig, coveredOrd, coveredID, _, _, err := reader.loadPage(t.Context(), sess, requireHistoryBudget(t, svc, sess), false)
		testutil.FailErr(t, "load page", err)
		wantLast := canonical[len(canonical)-1]
		if coveredOrd != wantLast.Ord || coveredID != wantLast.ID {
			t.Fatalf("boundary = (%d,%s), want second-res (%d,%s)", coveredOrd, coveredID, wantLast.Ord, wantLast.ID)
		}
		filtered := api.FilterPromptHistory(orig)
		assertPairedExchanges(t, filtered)
		if countID(filtered, "second-asst") != 1 || countID(filtered, "second-res") != 1 {
			t.Fatalf("second group missing in filtered prompt: asst=%d res=%d", countID(filtered, "second-asst"), countID(filtered, "second-res"))
		}
	})

	// 2. Next assistant starts a second tool-call group with no result yet (in-flight):
	// must defer safely without advancing coverage over the unanswered second assistant.
	t.Run("second_tool_group_inflight_defers_safely", func(t *testing.T) {
		svc, sqlStore, sess := newTurnSession(t, cfg)
		seedAbandonedPrefix(t, sqlStore, sess.ID, []api.Message{
			{ID: "second-inflight", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "second-pending", Name: "read"}}},
		})
		sc := svc.Compactor.(*compaction.SimpleCompactor)
		hasMore, wrote, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
		if hasMore || wrote {
			t.Fatalf("inflight second group: hasMore=%v wrote=%v, want false, false", hasMore, wrote)
		}
		if _, ok, _ := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID); ok {
			t.Fatal("must not publish coverage over unanswered second assistant tool call")
		}
	})

	// 3. Next assistant is an unsettled live draft: must not treat as closing turn or cover it.
	t.Run("unsettled_live_draft_not_covered", func(t *testing.T) {
		svc, sqlStore, sess := newTurnSession(t, cfg)
		seedAbandonedPrefix(t, sqlStore, sess.ID, []api.Message{
			{ID: "live-draft", Role: api.MessageRoleAssistant, DraftStatus: api.DraftStatusLive, Content: "streaming..."},
		})
		sc := svc.Compactor.(*compaction.SimpleCompactor)
		hasMore, wrote, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
		if hasMore || wrote {
			t.Fatalf("live draft after abandoned call: hasMore=%v wrote=%v, want false, false", hasMore, wrote)
		}
		if _, ok, _ := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID); ok {
			t.Fatal("must not publish coverage over unsettled live draft")
		}
	})
}

func TestAdoptLegacyIncompleteViewPreservesCanonicalAcrossWorkStartAdvance(t *testing.T) {
	cases := []struct {
		name      string
		buildView func(canonical []api.Message) store.CompactionView
		wantIDs   []string
	}{
		{
			name: "tail_shortfall_drops_trailing_tool_call",
			buildView: func(canonical []api.Message) store.CompactionView {
				coveredRow := canonical[32] // assistant-15 (ord 33)
				msgs := []api.Message{
					{ID: "checkpoint", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, CompactionCheckpoint: true, Content: "checkpoint"},
					{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "summary"}}},
					canonical[1],
				}
				for _, r := range canonical {
					if r.Ord >= 11 && r.Ord <= 32 {
						msgs = append(msgs, r)
					}
				}
				return store.CompactionView{
					Generation: 1, CoveredThroughOrd: coveredRow.Ord, CoveredThroughID: coveredRow.ID, SourceSeq: canonical[len(canonical)-1].Seq,
					Messages: msgs,
					Continuation: &messageview.Continuation{
						Format: messageview.ContinuationFormat, ThroughOrd: 10, SummaryThroughOrd: 10, Window: 8192, Reason: "summarized",
					},
				}
			},
			wantIDs: []string{"assistant-15", "result-15"},
		},
		{
			name: "internal_uncompacted_gap_with_orphan_tool_result",
			buildView: func(canonical []api.Message) store.CompactionView {
				coveredRow := canonical[49] // ord 50
				msgs := []api.Message{
					{ID: "checkpoint", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, CompactionCheckpoint: true, Content: "checkpoint"},
					{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "summary"}}},
					canonical[1],
				}
				for _, r := range canonical {
					if r.Ord >= 11 && r.Ord <= 50 && r.ID != "assistant-15" {
						msgs = append(msgs, r)
					}
				}
				return store.CompactionView{
					Generation: 1, CoveredThroughOrd: coveredRow.Ord, CoveredThroughID: coveredRow.ID, SourceSeq: canonical[len(canonical)-1].Seq,
					Messages: msgs,
					Continuation: &messageview.Continuation{
						Format: messageview.ContinuationFormat, ThroughOrd: 10, SummaryThroughOrd: 10, Window: 8192, Reason: "summarized",
					},
				}
			},
			wantIDs: []string{"assistant-15", "result-15"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := boundaryTestConfig(t)
			svc, sqlStore, sess := newTurnSession(t, cfg)
			canonical := seedTurn(t, sqlStore, sess.ID, 40, "body")
			view := tc.buildView(canonical)
			testutil.FailErr(t, "put legacy incomplete view", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, view))
			sess.CompactionGeneration = view.Generation

			projBefore := loadProjected(t, svc, sess)
			assertPairedExchanges(t, projBefore)
			assertNoDuplicateOrds(t, projBefore)
			for _, id := range tc.wantIDs {
				if countID(projBefore, id) != 1 {
					t.Fatalf("before advance: count(%s)=%d, want 1", id, countID(projBefore, id))
				}
			}

			var extra []api.Message
			for i := 40; i < 110; i++ {
				extra = append(extra, turnExchange(i, fmt.Sprintf("extra-%d", i))...)
			}
			testutil.FailErr(t, "append extra exchanges", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, extra...))

			projAfter := loadProjected(t, svc, sess)
			assertPairedExchanges(t, projAfter)
			assertNoDuplicateOrds(t, projAfter)
			for _, id := range tc.wantIDs {
				if countID(projAfter, id) != 1 {
					t.Fatalf("after workStart advance: count(%s)=%d, want 1", id, countID(projAfter, id))
				}
			}
		})
	}
}

func TestLegacyPartialParallelViewHealedOnAdoptionAndRecompaction(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 32768, HardCeilingPct: 92, TargetPct: 12})
	svc, sqlStore := newCompactionManager(t, cfg)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	rows := []api.Message{
		{ID: "before", Role: api.MessageRoleAssistant, Content: boundaryBody},
		{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Parallel legacy"},
	}
	for i := range 15 {
		rows = append(rows, turnExchange(i, boundaryBody)...)
	}
	rows = append(rows,
		api.Message{ID: "par-asst", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "c1", Name: "read"}, {ID: "c2", Name: "read"},
		}},
		api.Message{ID: "par-res-1", Role: api.MessageRoleTool, Content: boundaryBody, ToolResult: &api.ToolResult{
			Tool: "read", ToolCallID: "c1", AssistantMessageID: "par-asst", Content: boundaryBody, Outcome: api.ToolResultOutcomeCompleted}},
		api.Message{ID: "par-res-2", Role: api.MessageRoleTool, Content: boundaryBody, ToolResult: &api.ToolResult{
			Tool: "read", ToolCallID: "c2", AssistantMessageID: "par-asst", Content: boundaryBody, Outcome: api.ToolResultOutcomeCompleted}},
	)
	for i := 16; i < 40; i++ {
		rows = append(rows, turnExchange(i, boundaryBody)...)
	}
	canonical := seedBoundaryRows(t, sqlStore, sess.ID, rows)

	// Legacy gen=1 stopped right after par-res-1 (ord 34), stripping c2 from par-asst (ord 33).
	// par-res-2 (ord 35) lies beyond CoveredThroughOrd.
	coveredRow := canonical[33] // par-res-1
	if coveredRow.ID != "par-res-1" {
		t.Fatalf("expected par-res-1 at index 33, got %s", coveredRow.ID)
	}
	msgs := []api.Message{
		{ID: "checkpoint", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, CompactionCheckpoint: true, Content: "checkpoint"},
		{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "summary"}}},
		canonical[1],
	}
	for _, r := range canonical {
		if r.Ord >= 11 && r.Ord <= coveredRow.Ord {
			if r.ID == "par-asst" {
				r.ToolCalls = []api.ToolCall{{ID: "c1", Name: "read"}}
			}
			msgs = append(msgs, r)
		}
	}
	edited := canonical[3]
	edited.Content += " edited"
	edited, err = storetest.ReplaceMessage(t.Context(), sqlStore.Transcript, sess.ID, edited.ID, edited)
	testutil.FailErr(t, "edit summarized row before checkpoint", err)
	view := store.CompactionView{
		Generation: 1, CoveredThroughOrd: coveredRow.Ord, CoveredThroughID: coveredRow.ID, SourceSeq: edited.Seq,
		Messages: msgs,
		Continuation: &messageview.Continuation{
			Format: messageview.ContinuationFormat, ThroughOrd: 10, SummaryThroughOrd: 10, Window: 32768, Reason: "summarized",
		},
	}
	testutil.FailErr(t, "put legacy partial parallel view", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, view))
	sess.CompactionGeneration = 1
	reader := compactionReader{transcript: svc.transcriptStore, compaction: svc.compactionStore}
	_, _, _, sourceSeq, _, err := reader.loadPage(t.Context(), sess, requireHistoryBudget(t, svc, sess), false)
	testutil.FailErr(t, "load repaired coverage", err)
	if sourceSeq != edited.Seq {
		t.Fatalf("repaired source revision %d lost summarized edit %d", sourceSeq, edited.Seq)
	}

	// 1. Prompt adoption across workStart advance (total 223 rows <= 256 maxRows, > 128 working set)
	// restores canonical par-asst with both calls + both results.
	var extra []api.Message
	for i := 40; i < 110; i++ {
		extra = append(extra, turnExchange(i, boundaryBody)...)
	}
	testutil.FailErr(t, "append extra", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, extra...))

	proj := loadProjected(t, svc, sess)
	assertPairedExchanges(t, proj)
	assertNoDuplicateOrds(t, proj)
	idx := indexOfID(proj, "par-asst")
	if idx < 0 || len(proj[idx].ToolCalls) != 2 {
		t.Fatalf("prompt adoption: expected restored canonical par-asst with 2 tool calls, got idx=%d", idx)
	}
	if countID(proj, "par-res-1") != 1 || countID(proj, "par-res-2") != 1 {
		t.Fatalf("prompt adoption: missing parallel results r1=%d r2=%d", countID(proj, "par-res-1"), countID(proj, "par-res-2"))
	}

	// 2. Re-compaction (loadCompactionPage) detects orphan par-res-2 in suffix and heals par-asst canonically.
	var more []api.Message
	for i := 110; i < 140; i++ {
		more = append(more, turnExchange(i, boundaryBody)...)
	}
	testutil.FailErr(t, "append pressure rows", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, more...))
	sc := svc.Compactor.(*compaction.SimpleCompactor)
	_, wrote, _ := svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	if !wrote {
		t.Fatal("expected recompaction to publish healed gen 2")
	}
	healed, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get healed gen 2 view", err)
	if !ok {
		t.Fatal("expected healed gen 2 view")
	}
	hIdx := indexOfID(healed.Messages, "par-asst")
	if hIdx >= 0 && len(healed.Messages[hIdx].ToolCalls) != 2 {
		t.Fatalf("recompaction: healed par-asst has %d calls, want 2", len(healed.Messages[hIdx].ToolCalls))
	}
	assertPairedExchanges(t, healed.Messages)
	assertNoDuplicateOrds(t, healed.Messages)
}

func TestApplyViewDropsCoveredPreAdoptionNoticesAndPreservesPostViewGaps(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, HardCeilingPct: 92, TargetPct: 31})

	t.Run("covered_pre_adoption_notices_dropped_for_stable_next_turn_prefix", func(t *testing.T) {
		svc, sqlStore, sess := newTurnSession(t, cfg)
		canonical := seedTurn(t, sqlStore, sess.ID, 90, "body") // ord 1..182
		// Simulate pre-adoption truncated canonical history containing notices for 1..31
		// (opener ord 2 retained, tail starts at ord 32).
		preNotices, err := tailOmissionNotices(t.Context(), store.HistorySnapshot{Canonical: canonical}, 0, 32, canonical[1:2])
		testutil.FailErr(t, "render pre-adoption notices", err)
		if len(preNotices) == 0 {
			t.Fatal("expected pre-adoption omission notices")
		}
		preHistory := append([]api.Message{canonical[1]}, canonical[31:]...)
		preHistory = insertHistoryCoverageNotices(preHistory, preNotices, 32)

		// Publish gen=1 covering 1..180 (summarizing 1..40), so 1..31 are now covered.
		publishCoverage(t, svc, sqlStore, sess, canonical, 180, 40)
		sess.CompactionGeneration = 0

		// Step N: apply gen=1 onto the pre-adoption truncated history.
		adopted := svc.ApplyView(t.Context(), sess, preHistory)
		for _, m := range adopted {
			if messageview.IsHistoryCoverageNotice(m) {
				t.Fatalf("stale pre-adoption notice leaked after gen=1 adoption: id=%s signal=%s", m.ID, m.HostSignalID)
			}
		}

		// Step N+1: reload directly from snapshot (projectViewTail + ApplyView).
		nextTurn := loadProjected(t, svc, sess)
		for _, m := range nextTurn {
			if messageview.IsHistoryCoverageNotice(m) {
				t.Fatalf("unexpected notice on next turn: id=%s signal=%s", m.ID, m.HostSignalID)
			}
		}
		if len(adopted) != len(nextTurn) {
			t.Fatalf("adjacent-turn prefix drift: adopted len=%d, nextTurn len=%d", len(adopted), len(nextTurn))
		}
		for i := range adopted {
			if adopted[i].ID != nextTurn[i].ID || adopted[i].Ord != nextTurn[i].Ord {
				t.Fatalf("prefix mismatch at %d: adopted=(%s,%d) nextTurn=(%s,%d)",
					i, adopted[i].ID, adopted[i].Ord, nextTurn[i].ID, nextTurn[i].Ord)
			}
		}
	})

	t.Run("genuine_post_view_gap_emits_truthful_notice", func(t *testing.T) {
		svc, sqlStore, sess := newTurnSession(t, cfg)
		canonical := seedTurn(t, sqlStore, sess.ID, 90, "body") // ord 1..182
		// Pre-adoption history had notices for 1..99 (tail starts at ord 100).
		preNotices, err := tailOmissionNotices(t.Context(), store.HistorySnapshot{Canonical: canonical}, 0, 100, canonical[1:2])
		testutil.FailErr(t, "render pre-adoption notices", err)
		preHistory := append([]api.Message{canonical[1]}, canonical[99:]...)
		preHistory = insertHistoryCoverageNotices(preHistory, preNotices, 100)

		// Publish gen=1 covering only 1..60 (summarizing 1..40), leaving genuine post-view gap 61..99.
		publishCoverage(t, svc, sqlStore, sess, canonical, 60, 40)
		sess.CompactionGeneration = 0

		adopted := svc.ApplyView(t.Context(), sess, preHistory)
		var signals []string
		for _, m := range adopted {
			if messageview.IsHistoryCoverageNotice(m) {
				signals = append(signals, m.HostSignalID)
			}
		}
		want := []string{formatOmissionSignal(61, 99)}
		if len(signals) != 1 || signals[0] != want[0] {
			t.Fatalf("post-view omission signals = %v, want %v", signals, want)
		}
	})
}

func TestApplyViewSplitsPostViewOmissionsAroundRetainedRow(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := boundaryTestConfig(t)
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, HardCeilingPct: 92, TargetPct: 31})

	for _, placement := range []string{"tail", "beforeIntent", "opener"} {
		t.Run(placement, func(t *testing.T) {
			svc, sqlStore, sess := newTurnSession(t, cfg)
			rows := make([]api.Message, 0, 120)
			for ord := 1; ord <= 120; ord++ {
				msg := api.Message{ID: fmt.Sprintf("m-%03d", ord), Role: api.MessageRoleAssistant, Content: fmt.Sprintf("msg %d", ord)}
				switch {
				case placement == "tail" && ord == 2:
					msg = api.Message{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "task"}
				case placement == "beforeIntent" && ord == 100:
					msg = api.Message{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "task"}
				case placement == "opener" && ord == 80:
					msg = api.Message{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "task"}
				}
				rows = append(rows, msg)
			}
			canonical := seedBoundaryRows(t, sqlStore, sess.ID, rows)

			// Pre-adoption history retains ord 80 and suffix 100..120 (with an unrelated gap at 105..107),
			// plus a straddling pre-adoption omission notice covering [1..99].
			preHistory := make([]api.Message, 0, 25)
			if placement == "tail" {
				preHistory = append(preHistory, canonical[1]) // opener at ord 2
			}
			preHistory = append(preHistory, canonical[79]) // retained row at ord 80
			for i := 99; i < len(canonical); i++ {
				if canonical[i].Ord >= 105 && canonical[i].Ord <= 107 {
					continue // unrelated canonical gap must not be inferred as an omission
				}
				preHistory = append(preHistory, canonical[i])
			}
			notice, err := omissionNotice(t.Context(), historyCoverageNoticeID, 1, 99, nil)
			testutil.FailErr(t, "render pre-adoption notice", err)
			preHistory = insertHistoryCoverageNotices(preHistory, []api.Message{*notice}, 100)

			// Summary-only view covering 1..60.
			testutil.FailErr(t, "put view covering 1..60", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
				Generation: 1, CoveredThroughOrd: canonical[59].Ord, CoveredThroughID: canonical[59].ID, SourceSeq: canonical[len(canonical)-1].Seq,
				Messages: []api.Message{{
					ID: "sum-1-60", Role: api.MessageRoleAssistant, Content: "Summary 1..60",
					ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary 1..60"}},
				}},
			}))
			sess.CompactionGeneration = 0

			adopted := svc.ApplyView(t.Context(), sess, preHistory)
			var signals []string
			for _, m := range adopted {
				if messageview.IsHistoryCoverageNotice(m) {
					signals = append(signals, m.HostSignalID)
				}
			}
			want := []string{formatOmissionSignal(61, 79), formatOmissionSignal(81, 99)}
			if len(signals) != 2 || signals[0] != want[0] || signals[1] != want[1] {
				t.Fatalf("%s: post-view omission signals = %v, want %v", placement, signals, want)
			}
		})
	}
}

func TestApplyViewReturnsAuthoritativeHistoryOnNoticeRenderFailure(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t)) })
	cfg := boundaryTestConfig(t)
	svc, sqlStore, sess := newTurnSession(t, cfg)
	canonical := seedTurn(t, sqlStore, sess.ID, 60, "body") // ord 1..122

	// Pre-adoption history has straddling notice [1..99] and tail 100+.
	notice, err := omissionNotice(t.Context(), historyCoverageNoticeID, 1, 99, nil)
	testutil.FailErr(t, "render pre-adoption notice", err)
	preHistory := append([]api.Message{canonical[1]}, canonical[99:]...)
	preHistory = insertHistoryCoverageNotices(preHistory, []api.Message{*notice}, 100)

	// Summary-only view covering 1..60 (Continuation == nil so notice rendering is the failing step).
	testutil.FailErr(t, "put view covering 1..60", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: canonical[59].Ord, CoveredThroughID: canonical[59].ID, SourceSeq: canonical[len(canonical)-1].Seq,
		Messages: []api.Message{{
			ID: "sum-1-60", Role: api.MessageRoleAssistant, Content: "Summary 1..60",
			ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary 1..60"}},
		}},
	}))
	sess.CompactionGeneration = 0

	// Force omission-notice rendering to fail.
	guidance.SetGuidanceRenderer(nil)
	got := svc.ApplyView(t.Context(), sess, preHistory)
	if sess.CompactionGeneration != 0 {
		t.Fatalf("CompactionGeneration mutated to %d on notice render failure, want 0", sess.CompactionGeneration)
	}
	if len(got) != len(preHistory) {
		t.Fatalf("expected authoritative preHistory (len=%d), got len=%d", len(preHistory), len(got))
	}
	for i := range preHistory {
		if got[i].ID != preHistory[i].ID || got[i].HostSignalID != preHistory[i].HostSignalID {
			t.Fatalf("mismatch at %d: got=(%s,%s) want=(%s,%s)", i, got[i].ID, got[i].HostSignalID, preHistory[i].ID, preHistory[i].HostSignalID)
		}
	}
}

func TestFitRequestStraddlingAndSplitNoticesPreserveAuthorityOnce(t *testing.T) {
	installRewordedContinuationRenderer(t)
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "large", ContextLength: 196608}})}

	for _, split := range []bool{false, true} {
		name := "single_clipped"
		if split {
			name = "split_around_retained_row"
		}
		t.Run(name, func(t *testing.T) {
			cfg := boundaryTestConfig(t)
			cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 196608, HardCeilingPct: 81, TargetPct: 20})
			svc, sqlStore, sess := newTurnSession(t, cfg)
			sess.ProviderID, sess.Model = "fixture", "large"
			svc.recordsReadable = func(context.Context, *api.Session) bool { return true }

			rows := make([]api.Message, 0, 110)
			for ord := 1; ord <= 110; ord++ {
				if ord == 2 {
					rows = append(rows, api.Message{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "task"})
					continue
				}
				rows = append(rows, api.Message{ID: fmt.Sprintf("m-%03d", ord), Role: api.MessageRoleAssistant, Content: fmt.Sprintf("obs %d", ord)})
			}
			canonical := seedBoundaryRows(t, sqlStore, sess.ID, rows)
			testutil.FailErr(t, "put view covering 1..60", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
				Generation: 1, CoveredThroughOrd: canonical[59].Ord, CoveredThroughID: canonical[59].ID, SourceSeq: canonical[len(canonical)-1].Seq,
				Messages: []api.Message{{
					ID: "sum-1-60", Role: api.MessageRoleAssistant, Content: "Summary",
					ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary"}},
				}},
			}))

			staleNotice := api.Message{
				ID:              historyCoverageNoticeID,
				Role:            api.MessageRoleSystem,
				Origin:          api.MessageOriginHost,
				Authority:       api.ContentAuthoritySystem,
				TrustTier:       api.ContentTrustTierTrusted,
				HostSignalID:    formatOmissionSignal(1, 99),
				ContextPinned:   true,
				RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage, ModelProjected: true, OmittedFromOrd: 1, OmittedThroughOrd: 99},
				ContentParts: []api.MessageContentPart{{
					Source:    api.ContentSourceAuthorityNotice,
					Content:   "Authority header",
					Origin:    api.MessageOriginHost,
					Authority: api.ContentAuthoritySystem,
					TrustTier: api.ContentTrustTierTrusted,
				}},
				Content: "Authority header\n\nStale wording with `recall(history={\"after_ord\":0,\"through_ord\":99})`",
			}
			assembled := []api.Message{canonical[1], staleNotice}
			if split {
				assembled = append(assembled, canonical[79]) // retained row at ord 80 splits [61..99]
			}
			assembled = append(assembled, canonical[99:]...)

			req := modelcall.CompletionRequest{
				Model:    "large",
				Messages: assembled,
				Tools:    []tools.ToolMeta{{Name: "read", ArgsSchema: map[string]any{"type": "object"}}},
			}
			fitted, err := svc.FitRequest(t.Context(), sess, assembled, req, budgets, nil)
			testutil.FailErr(t, "FitRequest", err)

			var (
				signals        []string
				authorityCount int
			)
			for _, m := range fitted.Messages {
				if !messageview.IsHistoryCoverageNotice(m) {
					continue
				}
				signals = append(signals, m.HostSignalID)
				if strings.Contains(m.Content, "sqlite3") || strings.Contains(m.Content, "recall(") {
					t.Fatalf("stale callable recall guidance leaked: %q", m.Content)
				}
				if len(m.ContentParts) > 0 && m.ContentParts[0].Source == api.ContentSourceAuthorityNotice {
					authorityCount++
				}
			}
			wantSignals := []string{formatOmissionSignal(61, 99)}
			if split {
				wantSignals = []string{formatOmissionSignal(61, 79), formatOmissionSignal(81, 99)}
			}
			if len(signals) != len(wantSignals) {
				t.Fatalf("signals = %v, want %v", signals, wantSignals)
			}
			for i := range wantSignals {
				if signals[i] != wantSignals[i] {
					t.Fatalf("signals = %v, want %v", signals, wantSignals)
				}
			}
			if authorityCount != 1 {
				t.Fatalf("authority header count = %d, want 1", authorityCount)
			}
		})
	}
}

func TestMixedBoundedAndUnparseableNoticesKeepDistinctIDs(t *testing.T) {
	installRewordedContinuationRenderer(t)
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "large", ContextLength: 196608}})}
	cfg := boundaryTestConfig(t)
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 196608, HardCeilingPct: 81, TargetPct: 20})
	svc, sqlStore, sess := newTurnSession(t, cfg)
	sess.ProviderID, sess.Model = "fixture", "large"
	svc.recordsReadable = func(context.Context, *api.Session) bool { return true }

	rows := make([]api.Message, 0, 110)
	for ord := 1; ord <= 110; ord++ {
		if ord == 2 {
			rows = append(rows, api.Message{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "task"})
			continue
		}
		rows = append(rows, api.Message{ID: fmt.Sprintf("m-%03d", ord), Role: api.MessageRoleAssistant, Content: fmt.Sprintf("obs %d", ord)})
	}
	canonical := seedBoundaryRows(t, sqlStore, sess.ID, rows)
	testutil.FailErr(t, "put view covering 1..60", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: canonical[59].Ord, CoveredThroughID: canonical[59].ID, SourceSeq: canonical[len(canonical)-1].Seq,
		Messages: []api.Message{{
			ID: "sum-1-60", Role: api.MessageRoleAssistant, Content: "Summary",
			ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary"}},
		}},
	}))

	earlierNotice, err := omissionNotice(t.Context(), historyCoverageNoticeID+":61:79", 61, 79, nil)
	testutil.FailErr(t, "render earlier bounded notice", err)
	unboundedNotice := api.Message{
		ID:            historyCoverageNoticeID,
		Role:          api.MessageRoleSystem,
		Origin:        api.MessageOriginHost,
		Authority:     api.ContentAuthoritySystem,
		TrustTier:     api.ContentTrustTierTrusted,
		ContextPinned: true,
		Content:       "Unbounded notice with stale `recall(history={\"after_ord\":0,\"through_ord\":99})`",
	}
	assembled := []api.Message{canonical[1], *earlierNotice, canonical[79], unboundedNotice}
	assembled = append(assembled, canonical[99:]...)

	// 1. ApplyView + reapplication must preserve both notices with distinct IDs and positions.
	adopted := svc.ApplyView(t.Context(), sess, assembled)
	reapplied := svc.ApplyView(t.Context(), sess, adopted)
	for label, msgs := range map[string][]api.Message{"adopted": adopted, "reapplied": reapplied} {
		idx61 := indexOfID(msgs, historyCoverageNoticeID+":61:79")
		idx80 := indexOfID(msgs, canonical[79].ID)
		idxBare := indexOfID(msgs, historyCoverageNoticeID)
		idx100 := indexOfID(msgs, canonical[99].ID)
		if idx61 < 0 || idxBare < 0 || !(idx61 < idx80 && idx80 < idxBare && idxBare < idx100) {
			t.Fatalf("%s: unexpected notice order idx61=%d idx80=%d idxBare=%d idx100=%d", label, idx61, idx80, idxBare, idx100)
		}
	}

	// 2. FitRequest must preserve both distinct notices with no stale callable recall text.
	sess.CompactionGeneration = 0
	req := modelcall.CompletionRequest{
		Model:    "large",
		Messages: assembled,
		Tools:    []tools.ToolMeta{{Name: "read", ArgsSchema: map[string]any{"type": "object"}}},
	}
	fitted, err := svc.FitRequest(t.Context(), sess, assembled, req, budgets, nil)
	testutil.FailErr(t, "FitRequest mixed notices", err)
	idx61 := indexOfID(fitted.Messages, historyCoverageNoticeID+":61:79")
	idx80 := indexOfID(fitted.Messages, canonical[79].ID)
	idxBare := indexOfID(fitted.Messages, historyCoverageNoticeID)
	idx100 := indexOfID(fitted.Messages, canonical[99].ID)
	if idx61 < 0 || idxBare < 0 || !(idx61 < idx80 && idx80 < idxBare && idxBare < idx100) {
		t.Fatalf("fitted: unexpected notice order idx61=%d idx80=%d idxBare=%d idx100=%d", idx61, idx80, idxBare, idx100)
	}
	if fitted.Messages[idx61].HostSignalID != formatOmissionSignal(61, 79) {
		t.Fatalf("earlier notice signal = %q, want 61..79", fitted.Messages[idx61].HostSignalID)
	}
	if fitted.Messages[idxBare].HostSignalID != formatOmissionSignal(81, 99) {
		t.Fatalf("second notice signal = %q, want 81..99", fitted.Messages[idxBare].HostSignalID)
	}
	for _, idx := range []int{idx61, idxBare} {
		if strings.Contains(fitted.Messages[idx].Content, "sqlite3") || strings.Contains(fitted.Messages[idx].Content, "recall(") {
			t.Fatalf("stale callable recall text leaked in notice %s: %q", fitted.Messages[idx].ID, fitted.Messages[idx].Content)
		}
	}
	reappliedFitted := svc.ApplyView(t.Context(), sess, fitted.Messages)
	rIdx61 := indexOfID(reappliedFitted, historyCoverageNoticeID+":61:79")
	rIdx80 := indexOfID(reappliedFitted, canonical[79].ID)
	rIdxBare := indexOfID(reappliedFitted, historyCoverageNoticeID)
	rIdx100 := indexOfID(reappliedFitted, canonical[99].ID)
	if rIdx61 < 0 || rIdxBare < 0 || !(rIdx61 < rIdx80 && rIdx80 < rIdxBare && rIdxBare < rIdx100) {
		t.Fatalf("reapplied fitted: unexpected notice order idx61=%d idx80=%d idxBare=%d idx100=%d", rIdx61, rIdx80, rIdxBare, rIdx100)
	}
	if reappliedFitted[rIdx61].HostSignalID != formatOmissionSignal(61, 79) || reappliedFitted[rIdxBare].HostSignalID != formatOmissionSignal(81, 99) {
		t.Fatalf("reapplied fitted signals = (%q, %q), want (61..79, 81..99)", reappliedFitted[rIdx61].HostSignalID, reappliedFitted[rIdxBare].HostSignalID)
	}
}
