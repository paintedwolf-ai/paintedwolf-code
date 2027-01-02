package history

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func turnExchange(i int, body string) []api.Message {
	callID := fmt.Sprintf("call-%d", i)
	assistant := fmt.Sprintf("assistant-%d", i)
	return []api.Message{
		{ID: assistant, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: callID, Name: "read"}}},
		{ID: fmt.Sprintf("result-%d", i), Role: api.MessageRoleTool, Content: body, ToolResult: &api.ToolResult{
			Tool: "read", ToolCallID: callID, AssistantMessageID: assistant, Content: body, Outcome: api.ToolResultOutcomeCompleted}},
	}
}

// seedTurn appends an older row, the human opener, and exchanges of two rows each.
func seedTurn(t *testing.T, sqlStore *store.Repositories, sessionID string, exchanges int, body string) []api.Message {
	t.Helper()
	rows := []api.Message{
		{ID: "before", Role: api.MessageRoleAssistant, Content: "earlier work"},
		{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Finish the migration"},
	}
	for i := range exchanges {
		rows = append(rows, turnExchange(i, body)...)
	}
	testutil.FailErr(t, "append turn", sqlStore.Transcript.AppendMessages(t.Context(), sessionID, rows...))
	canonical, err := sqlStore.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "read turn", err)
	return canonical
}

// publishCoverage stores a view whose copies of retained rows are distinguishable
// from canonical rows. The view is written for the window the session resolves,
// so the projection reads it as current rather than as a narrower receiver's.
func publishCoverage(t *testing.T, svc *Service, sqlStore *store.Repositories, sess *api.Session, canonical []api.Message, covered, summarized int64) {
	t.Helper()
	sessionID, window := sess.ID, requireHistoryBudget(t, svc, sess).ModelContextWindow
	messages := []api.Message{
		{ID: "checkpoint", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, CompactionCheckpoint: true, Content: "checkpoint"},
		{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "summary"}}},
	}
	var last api.Message
	for _, row := range canonical {
		if row.Ord > covered {
			break
		}
		last = row
		if row.Ord > summarized || row.ID == "opener" {
			if row.Role == api.MessageRoleTool {
				row.Content = viewCopy
			}
			messages = append(messages, row)
		}
	}
	testutil.FailErr(t, "publish coverage", sqlStore.Compaction.PutCompactionView(t.Context(), sessionID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: canonical[len(canonical)-1].Seq, Messages: messages,
		Continuation: &messageview.Continuation{Format: messageview.ContinuationFormat, ThroughOrd: summarized, SummaryThroughOrd: summarized,
			Window: window, Reason: "summarized"},
	}))
}

const viewCopy = "view copy"

func loadProjected(t *testing.T, svc *Service, sess *api.Session) []api.Message {
	t.Helper()
	loaded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "load history", err)
	return svc.ApplyView(t.Context(), sess, loaded)
}

func countID(rows []api.Message, id string) int {
	n := 0
	for _, row := range rows {
		if row.ID == id {
			n++
		}
	}
	return n
}

func indexOfID(rows []api.Message, id string) int {
	return slices.IndexFunc(rows, func(row api.Message) bool { return row.ID == id })
}

func assertPairedExchanges(t *testing.T, rows []api.Message) {
	t.Helper()
	calls := make(map[string]bool)
	for _, row := range rows {
		for _, call := range row.ToolCalls {
			calls[call.ID] = true
		}
		if row.Role == api.MessageRoleTool && row.ToolResult != nil && !calls[row.ToolResult.ToolCallID] {
			t.Fatalf("orphan tool result %s", row.ID)
		}
	}
}

func newTurnSession(t *testing.T, cfg compaction.CompactionConfig) (*Service, *store.Repositories, *api.Session) {
	t.Helper()
	svc, sqlStore := newCompactionManager(t, cfg)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return svc, sqlStore, sess
}

func TestShortActiveTurnStaysCanonicalAC_KV_02(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess := newTurnSession(t, cfg)
	canonical := seedTurn(t, sqlStore, sess.ID, 8, "short observation")
	publishCoverage(t, svc, sqlStore, sess, canonical, canonical[len(canonical)-1].Ord, 1)

	projected := loadProjected(t, svc, sess)

	var ids []string
	for _, row := range projected {
		if row.Ord > 1 {
			ids = append(ids, row.ID)
			if row.Content == viewCopy {
				t.Fatalf("%s took the view copy inside a turn that fits", row.ID)
			}
		}
	}
	want := make([]string, 0, len(canonical))
	for _, row := range canonical[1:] {
		want = append(want, row.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("active turn = %v, want %v", ids, want)
	}
	if indexOfID(projected, "summary") > indexOfID(projected, "opener") {
		t.Fatal("summary ending before the opener moved after it")
	}
	assertPairedExchanges(t, projected)
	if again := svc.ApplyView(t.Context(), sess, projected); len(again) != len(projected) {
		t.Fatalf("repeated application changed %d rows to %d", len(projected), len(again))
	}
}

func TestLongTurnReplacesOnlyValidatedOlderRangeAC_KV_01(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	seeded := func(t *testing.T) (*Service, *store.Repositories, *api.Session, []api.Message) {
		t.Helper()
		svc, sqlStore, sess := newTurnSession(t, cfg)
		return svc, sqlStore, sess, seedTurn(t, sqlStore, sess.ID, 160, "recorded observation")
	}
	_, _, _, canonical := seeded(t)
	start := activeWorkingSetStart(canonical, activeTurnAllocation(cfg), 0)
	if rows := len(canonical) - indexOfID(canonical, canonical[slices.IndexFunc(canonical, func(row api.Message) bool { return row.Ord == start })].ID); rows > ActiveTurnWorkingSetRows || rows < ActiveTurnWorkingSetRows-2*PrefixGridRowStep {
		t.Fatalf("working set holds %d rows, want at most %d with its reserve", rows, ActiveTurnWorkingSetRows)
	}

	t.Run("coverage before the boundary", func(t *testing.T) {
		svc, sqlStore, sess, canonical := seeded(t)
		publishCoverage(t, svc, sqlStore, sess, canonical, start+40, 120)
		projected := loadProjected(t, svc, sess)
		if countID(projected, "opener") != 1 || indexOfID(projected, "opener") >= indexOfID(projected, "assistant-100") {
			t.Fatalf("opener must appear once before later exchanges: %d", countID(projected, "opener"))
		}
		if indexOfID(projected, "opener") > indexOfID(projected, "summary") {
			t.Fatal("opener must precede a summary reaching into the turn")
		}
		for _, row := range projected {
			if row.Ord <= 0 || row.Role != api.MessageRoleTool {
				continue
			}
			if row.Ord <= 120 {
				t.Fatalf("summarized row %d retained beside its summary", row.Ord)
			}
			if fromView := row.Content == viewCopy; fromView != (row.Ord < start) {
				t.Fatalf("row %d view copy = %v with working set at %d", row.Ord, fromView, start)
			}
		}
		assertPairedExchanges(t, projected)
	})

	t.Run("summary spanning the boundary is not clipped", func(t *testing.T) {
		svc, sqlStore, sess, canonical := seeded(t)
		// Published summaries end on a complete exchange; start is an assistant row.
		summarized := start + 21
		publishCoverage(t, svc, sqlStore, sess, canonical, start+40, summarized)
		projected := loadProjected(t, svc, sess)
		if opener, summary := indexOfID(projected, "opener"), indexOfID(projected, "summary"); opener < 0 || opener > summary {
			t.Fatalf("opener %d must precede intra-turn continuation %d", opener, summary)
		}
		view, _, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "read view", err)
		if view.Continuation.ThroughOrd != summarized {
			t.Fatalf("stored coverage changed to %d", view.Continuation.ThroughOrd)
		}
		for _, row := range projected {
			if row.Ord > 0 && row.ID != "opener" && row.Ord <= summarized {
				t.Fatalf("row %d duplicated behind its summary", row.Ord)
			}
		}
		if last := projected[len(projected)-1]; last.ID != canonical[len(canonical)-1].ID {
			t.Fatalf("newest row = %s", last.ID)
		}
		assertPairedExchanges(t, projected)
	})
}

func TestCoverageLagKeepsGapOrNamesOmissionAC_KV_05(t *testing.T) {
	t.Run("uncovered gap stays canonical while it fits", func(t *testing.T) {
		cfg := compaction.DefaultCompactionConfig()
		svc, sqlStore, sess := newTurnSession(t, cfg)
		canonical := seedTurn(t, sqlStore, sess.ID, 100, "recorded observation")
		publishCoverage(t, svc, sqlStore, sess, canonical, 40, 20)
		projected := loadProjected(t, svc, sess)
		for _, row := range canonical {
			if row.Ord > 40 && countID(projected, row.ID) != 1 {
				t.Fatalf("uncovered row %d present %d times", row.Ord, countID(projected, row.ID))
			}
		}
		if countID(projected, historyCoverageNoticeID) != 0 {
			t.Fatal("omission named when the gap fit")
		}
		assertPairedExchanges(t, projected)
	})

	t.Run("hard limit names the omitted interval without coverage", func(t *testing.T) {
		cfg := compaction.DefaultCompactionConfig()
		svc, sqlStore, sess := newTurnSession(t, cfg)
		canonical := seedTurn(t, sqlStore, sess.ID, 300, "recorded observation")
		publishCoverage(t, svc, sqlStore, sess, canonical, 40, 20)
		// Load would schedule the compaction this gap calls for, and that
		// compaction may advance coverage before the view is read back. The
		// property here is that naming the omission does not.
		projected, err := svc.Project(t.Context(), sess)
		testutil.FailErr(t, "project history", err)
		noticeAt := indexOfID(projected, historyCoverageNoticeID)
		if noticeAt < 0 {
			t.Fatal("omission lacks a notice")
		}
		next := projected[noticeAt+1]
		want, err := omissionNotice(t.Context(), historyCoverageNoticeID, 41, next.Ord-1, nil)
		testutil.FailErr(t, "render expected notice", err)
		if projected[noticeAt].Content != want.Content {
			t.Fatalf("notice does not name interval 41-%d", next.Ord-1)
		}
		view, _, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "read view", err)
		if view.CoveredThroughOrd != 40 || view.Continuation.ThroughOrd != 20 {
			t.Fatalf("omission advanced coverage: %d/%d", view.CoveredThroughOrd, view.Continuation.ThroughOrd)
		}
		if countID(projected, "opener") != 1 {
			t.Fatal("omission lost the opener")
		}
		for _, row := range projected {
			if row.Ord > 40 && row.Ord < next.Ord && row.ID != "opener" {
				t.Fatalf("row %d inside the named omission", row.Ord)
			}
		}
		assertPairedExchanges(t, projected)
		if again := svc.ApplyView(t.Context(), sess, projected); countID(again, historyCoverageNoticeID) != 1 || len(again) != len(projected) {
			t.Fatal("repeated application changed the omission")
		}
	})

	t.Run("an edited row outdates only what was read from it", func(t *testing.T) {
		cfg := compaction.DefaultCompactionConfig()
		svc, sqlStore, sess := newTurnSession(t, cfg)
		canonical := seedTurn(t, sqlStore, sess.ID, 100, "recorded observation")
		publishCoverage(t, svc, sqlStore, sess, canonical, 40, 20)
		summarized, retained := canonical[5], canonical[30]
		for _, row := range []*api.Message{&summarized, &retained} {
			row.Content = "edited observation"
			_, err := storetest.ReplaceMessage(t.Context(), sqlStore.Transcript, sess.ID, row.ID, *row)
			testutil.FailErr(t, "edit covered row", err)
		}
		projected := loadProjected(t, svc, sess)
		if countID(projected, "summary") != 1 || countID(projected, retained.ID) != 1 || projected[indexOfID(projected, retained.ID)].Content != retained.Content {
			t.Fatal("the request lacks the record or the edited row it retains")
		}
		view, _, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "read repaired view", err)
		for _, source := range view.Continuation.Sources {
			if source.MessageID == summarized.ID && source.IsPendingReference() {
				return
			}
		}
		t.Fatalf("the edited row does not wait for a new summary: %+v", view.Continuation.Sources)
	})
}

func TestPublishedSummaryStopsBeforeWorkingSet(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 32768, HardCeilingPct: 82, TargetPct: 6})
	svc, sqlStore, sess := newTurnSession(t, cfg)
	seedTurn(t, sqlStore, sess.ID, 120, strings.Repeat("recorded observation ", 12))
	originals, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read turn", err)
	start := activeWorkingSetStart(originals, activeTurnAllocation(cfg), 0)
	_, err = svc.ForceCompact(t.Context(), sess.ID)
	testutil.FailErr(t, "force compact", err)
	view, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read view", err)
	if !ok || view.Continuation == nil || view.Continuation.ThroughOrd == 0 {
		t.Fatal("fixture published no summary")
	}
	if view.Continuation.ThroughOrd >= start {
		t.Fatalf("summary through %d crossed working set %d", view.Continuation.ThroughOrd, start)
	}
}

func TestWorkingSetBoundarySelection(t *testing.T) {
	big := strings.Repeat("x", 80_000)
	parallel := []api.Message{
		{ID: "a", Ord: 10, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "p1"}, {ID: "p2"}}},
		{ID: "r1", Ord: 11, Role: api.MessageRoleTool, Content: big, ToolResult: &api.ToolResult{ToolCallID: "p1"}},
		{ID: "s", Ord: 12, Role: api.MessageRoleSystem, Content: "host row"},
		{ID: "r2", Ord: 13, Role: api.MessageRoleTool, Content: "small", ToolResult: &api.ToolResult{ToolCallID: "p2"}},
		{ID: "b", Ord: 14, Role: api.MessageRoleAssistant, Content: "next"},
	}
	cases := []struct {
		name  string
		rows  []api.Message
		alloc workingSetAllocation
		start int64
		full  bool
	}{
		{name: "all fit", rows: parallel, alloc: workingSetAllocation{rows: 128, tokens: 100000, bytes: 1 << 20}, start: 10, full: true},
		{name: "cut keeps no parallel fragment", rows: parallel, alloc: workingSetAllocation{rows: 128, tokens: 100, bytes: 1 << 20}, start: 14},
		{name: "row target", rows: parallel, alloc: workingSetAllocation{rows: 1, tokens: 100000, bytes: 1 << 20}, start: 14},
		{name: "byte target", rows: parallel, alloc: workingSetAllocation{rows: 128, tokens: 1000000, bytes: 1000}, start: 14},
		{name: "oversized latest exchange stays whole", rows: parallel[:4], alloc: workingSetAllocation{rows: 1, tokens: 1, bytes: 1}, start: 10},
		{name: "pending results keep the call", rows: parallel[:2], alloc: workingSetAllocation{rows: 1, tokens: 1, bytes: 1}, start: 10},
		{name: "no rows", alloc: workingSetAllocation{rows: 1, tokens: 1, bytes: 1}, full: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectWorkingSetBoundary(tc.rows, tc.alloc, 0)
			if got.startOrd != tc.start || got.fullTurn != tc.full {
				t.Fatalf("boundary = %+v, want start %d full %v", got, tc.start, tc.full)
			}
		})
	}
}

func TestActiveTurnAllocationScalesWithHistoryShare(t *testing.T) {
	cases := []struct {
		name         string
		hard, target int
		window       int
		tokens       int
	}{
		{name: "capped budget uses half the target", hard: 167116, target: 68812, window: 196608, tokens: 34406},
		{name: "ordinary floor", hard: 100000, target: 20000, window: 131072, tokens: 16384},
		{name: "small model inherits no floor", hard: 10444, target: 4300, window: 12288},
		{name: "ceiling below the frame reserve", hard: 600, target: 400, window: 16384, tokens: 600},
		{name: "unknown ceiling", target: 400, tokens: 16384},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := compaction.CompactionConfig{HardCeilingTokens: tc.hard, TargetTokens: tc.target, ModelContextWindow: tc.window}
			alloc := activeTurnAllocation(cfg)
			if tc.tokens > 0 && alloc.tokens != tc.tokens {
				t.Fatalf("tokens = %d, want %d", alloc.tokens, tc.tokens)
			}
			if tc.tokens == 0 && alloc.tokens >= activeTurnRecentTokens {
				t.Fatalf("small model inherited floor: %d", alloc.tokens)
			}
			if alloc.rows != ActiveTurnWorkingSetRows || alloc.bytes != alloc.tokens*4 {
				t.Fatalf("allocation = %+v", alloc)
			}
		})
	}
}

type feedPolicy struct{ ref llm.ModelRef }

func (p feedPolicy) GetForProjectRoots([]string) (llm.ModelPolicy, error) {
	return llm.ModelPolicy{Coordinator: p.ref}, nil
}

type feedWindow struct{ window int }

func (f *feedWindow) ContextLength(string, string) int { return f.window }

type feedBudgets struct{ feed *feedWindow }

func (b feedBudgets) RequestBudget(ctx context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	catalog := modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "feed-model", ContextLength: b.feed.window}})
	return catalog.RequestBudget(ctx, req)
}

func requestForWithRecords(t *testing.T, sess *api.Session, frame string, rows []api.Message) modelcall.CompletionRequest {
	t.Helper()
	req := requestFor(sess, frame, rows)
	req.Tools = []tools.ToolMeta{commandToolMeta(t)}
	return req
}

func requestFor(sess *api.Session, frame string, rows []api.Message) modelcall.CompletionRequest {
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, ContextPinned: true, Content: frame}
	return modelcall.CompletionRequest{Model: sess.Model, Messages: append([]api.Message{standing}, rows...)}
}

func TestOneLiveConfigBoundsEveryRequestAC_KV_09(t *testing.T) {
	const providerWindow = 1_048_572
	feed := &feedWindow{}
	setup := func(t *testing.T, recall bool) (*Service, *store.Repositories, *api.Session) {
		t.Helper()
		svc, sqlStore := newCompactionManager(t, compaction.DefaultCompactionConfig())
		svc.Limits.SetModelSources(feedPolicy{llm.ModelRef{ProviderID: "fixture", Model: "feed-model"}}, feed)
		svc.recordsReadable = func(context.Context, *api.Session) bool { return recall }
		sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "feed-model"}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		return svc, sqlStore, sess
	}

	t.Run("feed resolving after load keeps one capped budget", func(t *testing.T) {
		svc, sqlStore, sess := setup(t, true)
		// An unknown window takes the catalog's one fallback.
		unknown := modelinfo.DefaultModelContextWindows().FallbackTrueWindow * compaction.DefaultCompactionConfig().LiveBudgetPct / 100
		for _, tc := range []struct{ window, live int }{{0, unknown}, {providerWindow, 196608}, {32768, 24576}} {
			feed.window = tc.window
			cfg := requireHistoryBudget(t, svc, sess)
			if cfg.ModelContextWindow != tc.live || cfg.HardCeilingTokens != tc.live*85/100 {
				t.Fatalf("window %d: live %d hard %d, want %d", tc.window, cfg.ModelContextWindow, cfg.HardCeilingTokens, tc.live)
			}
		}
		feed.window = providerWindow
		seedTurn(t, sqlStore, sess.ID, 120, strings.Repeat("recorded observation ", 200))
		feed.window = 65536
		_, err := svc.ForceCompact(t.Context(), sess.ID)
		testutil.FailErr(t, "force compact", err)
		view, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "read view", err)
		if !ok || view.Continuation == nil {
			t.Fatal("fixture published no continuation")
		}
		if want := requireHistoryBudget(t, svc, sess).ModelContextWindow; view.Continuation.Window != want || want != 49152 {
			t.Fatalf("view window %d, live config %d", view.Continuation.Window, want)
		}
	})

	for _, tc := range []struct {
		name   string
		window int
	}{{"million token window", providerWindow}, {"32K window", 32768}} {
		t.Run("replay stays under the ceiling on "+tc.name, func(t *testing.T) {
			svc, sqlStore, sess := setup(t, true)
			feed.window = tc.window
			hard := requireHistoryBudget(t, svc, sess).HardCeilingTokens
			seedTurn(t, sqlStore, sess.ID, 300, strings.Repeat("recorded observation ", 150))
			frame := strings.Repeat("Standing instructions. ", 400)
			for step := range 4 {
				testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, turnExchange(1000+step, strings.Repeat("recorded observation ", 150))...))
				history, err := svc.Load(t.Context(), sess)
				testutil.FailErr(t, "load", err)
				fitted, err := svc.FitRequest(t.Context(), sess, history, requestFor(sess, frame, history), feedBudgets{feed}, nil)
				testutil.FailErr(t, "fit", err)
				if input := modelcall.EstimateRequestInput(fitted); input > hard {
					t.Fatalf("step %d input %d exceeds hard ceiling %d", step, input, hard)
				}
				if countID(fitted.Messages, "opener") != 1 {
					t.Fatal("request lost the opener")
				}
				assertPairedExchanges(t, fitted.Messages)
			}
		})
	}

	t.Run("protected turn above the ceiling", func(t *testing.T) {
		huge := strings.Repeat("recorded observation ", 60_000)
		frame := strings.Repeat("Standing instructions. ", 400)
		feed.window = providerWindow

		svc, sqlStore, sess := setup(t, true)
		seedTurn(t, sqlStore, sess.ID, 1, huge)
		history, err := svc.Load(t.Context(), sess)
		testutil.FailErr(t, "load", err)
		hard := requireHistoryBudget(t, svc, sess).HardCeilingTokens
		fitted, err := svc.FitRequest(recordsReachCtx(t), sess, history, requestForWithRecords(t, sess, frame, history), feedBudgets{feed}, nil)
		testutil.FailErr(t, "bounded representation", err)
		if input := modelcall.EstimateRequestInput(fitted); input > hard {
			t.Fatalf("input %d exceeds hard ceiling %d", input, hard)
		}
		result := fitted.Messages[indexOfID(fitted.Messages, "result-0")]
		if len(result.Content) > 2048 || result.ToolResult.ToolCallID != "call-0" {
			t.Fatalf("result not bounded with its pairing: %d bytes", len(result.Content))
		}
		canonical, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "read canonical", err)
		if canonical[len(canonical)-1].Content != huge {
			t.Fatal("bounded representation changed canonical history")
		}

		noRecall, noRecallMem, noRecallSess := setup(t, false)
		seedTurn(t, noRecallMem, noRecallSess.ID, 1, huge)
		history, err = noRecall.Load(t.Context(), noRecallSess)
		testutil.FailErr(t, "load", err)
		_, err = noRecall.FitRequest(t.Context(), noRecallSess, history, requestFor(noRecallSess, frame, history), feedBudgets{feed}, nil)
		var capacity *failure.ProviderContextTooSmallError
		if !errors.As(err, &capacity) || capacity.PromptTokens <= hard {
			t.Fatalf("capacity outcome = %v", err)
		}
	})
}

func TestRestoredCoverageNeverClipsSummaryProse(t *testing.T) {
	prior := &messageview.Continuation{ThroughOrd: 80, SummaryThroughOrd: 60, Reason: "summarized",
		Summary: messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "fact", StartOrd: 1, EndOrd: 60}}},
		Sources: []messageview.ContinuationSource{{MessageID: "kept", Ord: 40, Command: "go test ./inventory"}, {MessageID: "restored", Ord: 70, Conclusion: "Inventory checks passed."}}}
	for _, tc := range []struct {
		name      string
		tailStart int64
		through   int64
		summary   int64
		facts     int
		reason    string
		sources   int
	}{
		{name: "tail after the summary keeps it", tailStart: 71, through: 70, summary: 60, facts: 1, reason: "summarized", sources: 2},
		{name: "tail inside the summary drops prose", tailStart: 50, through: 49, reason: "references_only", sources: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := restoredCoverage(prior, tc.tailStart)
			if got.ThroughOrd != tc.through || got.SummaryThroughOrd != tc.summary || len(got.Summary.Facts) != tc.facts || got.Reason != tc.reason || len(got.Sources) != tc.sources {
				t.Fatalf("restored coverage = %+v", got)
			}
		})
	}
	if prior.ThroughOrd != 80 || len(prior.Summary.Facts) != 1 {
		t.Fatal("restoring changed the published record")
	}
}

func TestRequestInputLimit(t *testing.T) {
	for _, tc := range []struct {
		name              string
		hard, frame, want int
	}{
		{"ceiling binds", 167116, 22000, 167116},
		{"frame near the ceiling keeps history room", 20000, 19000, 24000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestInputLimit(tc.hard, tc.frame); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
		})
	}
	if got := requestInputLimit(0, 100); got <= 100 {
		t.Fatalf("unknown ceiling limited input to %d", got)
	}
}

func TestApplyViewPreservesDeferredUnindexedLiveRows(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess := newTurnSession(t, cfg)
	canonical := seedTurn(t, sqlStore, sess.ID, 4, "observation")
	publishCoverage(t, svc, sqlStore, sess, canonical, canonical[0].Ord, canonical[0].Ord)

	deferred := api.Message{
		ID:      "deferred-nudge",
		Role:    api.MessageRoleUser,
		Origin:  api.MessageOriginHost,
		Content: "Repair closeout citations before finishing",
	}
	input := append(append([]api.Message(nil), canonical...), deferred)
	projected := svc.ApplyView(t.Context(), sess, input)
	if indexOfID(projected, "deferred-nudge") != len(projected)-1 {
		t.Fatalf("deferred nudge missing from projected tail: %+v", projected)
	}
	again := svc.ApplyView(t.Context(), sess, projected)
	if len(again) != len(projected) || indexOfID(again, "deferred-nudge") != len(again)-1 {
		t.Fatalf("repeated ApplyView dropped or duplicated rows: got %d want %d", len(again), len(projected))
	}
}

func TestDraftRecoveryExchangeKeepsCanonicalBoundaryAndViewSpliceIntact(t *testing.T) {
	recovery := api.Message{
		ID:           "recovery-33",
		Ord:          34,
		Role:         api.MessageRoleUser,
		Origin:       api.MessageOriginHost,
		Authority:    api.ContentAuthoritySystem,
		Visibility:   api.MessageVisibilityInternal,
		Kind:         api.MessageKindCoordinatorGuidance,
		HostSignalID: api.DraftRecoverySignal("draft-33", "guidance:RETRY"),
		Content:      "Rejected: retry with tool",
	}
	draft := api.Message{
		ID:          "draft-33",
		Ord:         33,
		Role:        api.MessageRoleAssistant,
		DraftStatus: api.DraftStatusCommitted,
		ToolCalls:   []api.ToolCall{{ID: "call-33", Name: "read"}},
	}
	result := api.Message{
		ID:         "result-33",
		Ord:        35,
		Role:       api.MessageRoleTool,
		Content:    "file body",
		ToolResult: &api.ToolResult{ToolCallID: "call-33", Tool: "read", Content: "file body"},
	}
	reordered := api.FilterPromptHistory([]api.Message{draft, result, recovery})
	if len(reordered) != 3 || reordered[0].ID != "recovery-33" || reordered[1].ID != "draft-33" || reordered[2].ID != "result-33" {
		t.Fatalf("unexpected FilterPromptHistory order: %+v", reordered)
	}
	if start := completeExchangeStart(reordered, 1); start != len(reordered) {
		t.Fatalf("completeExchangeStart split draft from preceding recovery at index %d", start)
	}
	boundary := selectWorkingSetBoundary(reordered, workingSetAllocation{rows: 16, tokens: 4096, bytes: 16384}, 0)
	if boundary.startOrd != 33 {
		t.Fatalf("working-set startOrd = %d, want draft ordinal 33", boundary.startOrd)
	}
	kept, firstDropped := rowsFromCut(reordered, 33)
	if len(kept) != 3 || firstDropped != 0 {
		t.Fatalf("rowsFromCut(33) kept=%d firstDropped=%d, want 3 and 0", len(kept), firstDropped)
	}

	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess := newTurnSession(t, cfg)
	canonical := seedTurn(t, sqlStore, sess.ID, 2, "observation")
	lastOrd := canonical[len(canonical)-1].Ord
	draft.Ord = lastOrd + 1
	recovery.Ord = lastOrd + 2
	result.Ord = lastOrd + 3
	testutil.FailErr(t, "append draft-recovery exchange", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, draft, recovery, result))
	all, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical messages", err)
	publishCoverage(t, svc, sqlStore, sess, all[:len(all)-3], lastOrd, lastOrd)

	filtered := api.FilterPromptHistory(all)
	projected := svc.ApplyView(t.Context(), sess, filtered)
	if indexOfID(projected, "recovery-33") < 0 || indexOfID(projected, "draft-33") < 0 || indexOfID(projected, "result-33") < 0 {
		t.Fatalf("ApplyView dropped part of draft-recovery exchange: %+v", projected)
	}
	if indexOfID(projected, "recovery-33") >= indexOfID(projected, "draft-33") {
		t.Fatalf("ApplyView lost recovery-before-draft order: %+v", projected)
	}
	assertPairedExchanges(t, projected)
}

func TestOmissionNoticeAndFitCutoffStopBeforePinnedCurrentTurnOpener(t *testing.T) {
	view := &store.CompactionView{Generation: 1, CoveredThroughOrd: 25}
	omission := requestOmission{view: view, firstDropped: 33, throughDropped: 50}
	kept := []api.Message{
		{ID: "sum", Role: api.MessageRoleAssistant, Content: "Summary", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary"}}},
		{ID: "goal", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Build tic-tac-toe"},
		{ID: "turn-2", Ord: 51, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Make the AI harder"},
		{ID: "call-53", Ord: 53, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c53", Name: "update_progress"}}},
		{ID: "res-54", Ord: 54, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{ToolCallID: "c53", Tool: "update_progress", Content: "ok"}},
	}
	at, from, through := omission.interval(kept, 33, 50)
	if at != 2 || from != 26 || through != 50 {
		t.Fatalf("interval = (at=%d, from=%d, through=%d), want (2, 26, 50)", at, from, through)
	}

	noViewOmission := requestOmission{firstDropped: 16, throughDropped: 20}
	noViewKept := []api.Message{
		{ID: "goal", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Build tic-tac-toe"},
		{ID: "turn-2", Ord: 21, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Add scoreboard"},
		{ID: "call-22", Ord: 22, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c22", Name: "update_progress"}}},
	}
	atNoView, fromNoView, throughNoView := noViewOmission.interval(noViewKept, 16, 20)
	if atNoView != 1 || fromNoView != 1 || throughNoView != 20 {
		t.Fatalf("no-view interval = (at=%d, from=%d, through=%d), want (1, 1, 20)", atNoView, fromNoView, throughNoView)
	}

	var tracker cutoffTracker
	key := cutoffKey{generation: 1, provider: "local", model: "gemma4:26b", window: 32768, hard: 28000, target: 20000}
	rows := []api.Message{
		kept[0],
		kept[1],
		{ID: "old-33", Ord: 33, Role: api.MessageRoleAssistant, Content: " Prior turn step"},
		{ID: "old-50", Ord: 50, Role: api.MessageRoleAssistant, Content: "Prior turn closeout"},
		kept[2],
		kept[3],
		kept[4],
	}
	tracker.noteFitMark(key, "sess-1", rows, kept)
	held, _ := tracker.heldFitMark(key, "sess-1", rows)
	if held.ord != 51 {
		t.Fatalf("heldFitMark = %d, want 51 (current turn opener)", held.ord)
	}
}

func TestApplyViewFiltersSplicedPromptHistoryAcrossBoundary(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess := newTurnSession(t, cfg)
	u1 := api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "First turn"}
	carrier := api.Message{
		ID:        "c1",
		Role:      api.MessageRoleAssistant,
		Content:   "Checking file.",
		ToolCalls: []api.ToolCall{{ID: "t1", Name: "read"}},
	}
	result := api.Message{
		ID:         "r1",
		Role:       api.MessageRoleTool,
		Content:    "body",
		ToolResult: &api.ToolResult{ToolCallID: "t1", Tool: "read", Content: "body"},
	}
	derived := api.Message{
		ID:      api.MidTurnNoteID("c1"),
		Role:    api.MessageRoleAssistant,
		Kind:    api.MessageKindAgentNote,
		Content: "Checking file.",
	}
	testutil.FailErr(t, "append messages", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, u1, carrier, result, derived))
	all, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	publishCoverage(t, svc, sqlStore, sess, all[:3], all[2].Ord, all[0].Ord)

	projected := svc.ApplyView(t.Context(), sess, all[2:])
	if indexOfID(projected, "c1") < 0 || indexOfID(projected, derived.ID) < 0 {
		t.Fatalf("expected ApplyView to retain spliced carrier and derived mid-turn note for loop guards: %+v", projected)
	}
	providerView := api.DropDerivedMidTurnNotes(projected)
	if indexOfID(providerView, "c1") < 0 || indexOfID(providerView, derived.ID) >= 0 {
		t.Fatalf("expected DropDerivedMidTurnNotes to drop duplicate derived mid-turn note across view+tail boundary: %+v", providerView)
	}
}
