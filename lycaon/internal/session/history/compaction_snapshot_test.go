package history

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSynthesisKeepsRecoveryAddressesOutsideItsCapturedPage(t *testing.T) {
	record := &messageview.Continuation{Format: 1, ThroughOrd: 11, SummaryThroughOrd: 1,
		Sources: []messageview.ContinuationSource{
			{MessageID: "original-result", Ord: 1, Tool: "read", Handles: []string{"read#1"}, Disposition: "summary_and_reference"},
			{MessageID: "new-observation", Ord: 11, Disposition: "reference"},
		}}
	sc := compaction.NewSimpleCompactor(compaction.DefaultCompactionConfig(), llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "New observation"})
	enriched, err := sc.EnrichContinuation(t.Context(), compaction.SessionInfo{PriorContinuation: record},
		[]api.Message{{ID: "new-observation", Ord: 11, Role: api.MessageRoleAssistant, Content: "New observation"}}, record, nil)
	testutil.FailErr(t, "enrich captured page", err)
	if len(enriched.Sources) != 2 || enriched.Sources[0].MessageID != "original-result" || len(enriched.Sources[0].Handles) != 1 || enriched.SummaryThroughOrd != 11 {
		t.Fatal("summary enrichment displaced an earlier canonical recovery address")
	}
}

func TestDelayedSynthesisLeavesNewerProjectionIntact(t *testing.T) {
	for _, newerSummary := range []bool{false, true} {
		t.Run(fmt.Sprint(newerSummary), func(t *testing.T) {
			sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "append sources", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
				api.Message{ID: "one", Role: api.MessageRoleTool, Content: "first observation"},
				api.Message{ID: "two", Role: api.MessageRoleTool, Content: "second observation"}))
			rows, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
			testutil.FailErr(t, "read sources", err)
			snapshot := store.CompactionView{CoveredThroughOrd: rows[0].Ord, CoveredThroughID: rows[0].ID, SourceSeq: rows[0].Seq}
			record := &messageview.Continuation{Format: messageview.ContinuationFormat, ThroughOrd: rows[1].Ord, Window: 8192,
				Sources: []messageview.ContinuationSource{{MessageID: "two", Ord: rows[1].Ord, Disposition: "reference"}}}
			if newerSummary {
				record.SummaryThroughOrd = rows[1].Ord
				record.Summary.Facts = []messageview.ContinuationSummaryItem{{Text: "newer accepted clue", StartOrd: rows[0].Ord, EndOrd: rows[1].Ord}}
			}
			testutil.FailErr(t, "publish newer baseline", sessionStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
				Generation: 1, CoveredThroughOrd: rows[1].Ord, CoveredThroughID: rows[1].ID, SourceSeq: rows[1].Seq, Continuation: record,
				Messages: []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: strings.Repeat("Earlier continuation. ", 100),
					ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: strings.Repeat("Earlier continuation. ", 100)}}}},
			}))
			enriched := &messageview.Continuation{ThroughOrd: rows[0].Ord, SummaryThroughOrd: rows[0].Ord,
				Summary: messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "delayed clue", StartOrd: rows[0].Ord, EndOrd: rows[0].Ord}}}}
			history := &Service{sessionStore: sessionStore.Sessions, transcriptStore: sessionStore.Transcript, compactionStore: sessionStore.Compaction}
			if err := publishTestSynthesis(t.Context(), history, compaction.SessionInfo{ID: sess.ID}, snapshot, enriched); !errors.Is(err, synthesisStale) {
				t.Fatalf("expected stale synthesis, got %v", err)
			}
			view, _, err := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
			testutil.FailErr(t, "read enriched view", err)
			if view.CoveredThroughOrd != rows[1].Ord || view.Continuation.Sources[0].MessageID != "two" {
				t.Fatal("delayed synthesis replaced newer recovery coordinates")
			}
			if view.Generation != 1 || !reflect.DeepEqual(view.Continuation.Summary, record.Summary) {
				t.Fatalf("accepted summary = %+v, generation = %d", view.Continuation, view.Generation)
			}
		})
	}
}

func TestDelayedSynthesisRejectsChangedCanonicalSource(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append source", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "source", Role: api.MessageRoleAssistant, Content: "original fact"}))
	rows, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read source", err)
	source := rows[0]
	snapshot := store.CompactionView{Generation: 1, CoveredThroughOrd: source.Ord,
		CoveredThroughID: source.ID, SourceSeq: source.Seq,
		Continuation: &messageview.Continuation{ThroughOrd: source.Ord}}
	testutil.FailErr(t, "publish baseline", sessionStore.Compaction.PutCompactionView(t.Context(), sess.ID, snapshot))
	source.Content = "corrected fact"
	_, err = storetest.ReplaceMessage(t.Context(), sessionStore.Transcript, sess.ID, source.ID, source)
	testutil.FailErr(t, "correct source", err)
	enriched := &messageview.Continuation{ThroughOrd: source.Ord, SummaryThroughOrd: source.Ord,
		Summary: messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "original fact", StartOrd: source.Ord, EndOrd: source.Ord}}}}
	if err := publishTestSynthesis(t.Context(), &Service{sessionStore: sessionStore.Sessions, transcriptStore: sessionStore.Transcript, compactionStore: sessionStore.Compaction}, compaction.SessionInfo{ID: sess.ID}, snapshot, enriched); !errors.Is(err, synthesisStale) {
		t.Fatalf("expected stale synthesis, got %v", err)
	}
	current, err := sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "read generation", err)
	if current.CompactionGeneration != 1 {
		t.Fatal("stale synthesis published after canonical correction")
	}
	canonical, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read correction", err)
	if canonical[0].Content != "corrected fact" {
		t.Fatal("synthesis replaced the canonical correction")
	}
}

type compactionInterleavedStore struct {
	Transcript
	beforeSuffix func()
}

func (s *compactionInterleavedStore) ReadMessageWindow(ctx context.Context, id string, window messageview.MessageWindow) ([]api.Message, error) {
	s.beforeSuffix()
	return s.Transcript.ReadMessageWindow(ctx, id, window)
}

func TestCompactionSuffixCannotMaskConcurrentPrefixEdit(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append prefix", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "original", Role: api.MessageRoleAssistant, Content: "original fact"}))
	rows, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read prefix", err)
	last := rows[len(rows)-1]
	testutil.FailErr(t, "publish initial view", sessionStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq,
		Messages: []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: "original fact summarized"}},
	}))
	sess, err = sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "read generation", err)
	history := &Service{sessionStore: sessionStore.Sessions, compactionStore: sessionStore.Compaction, transcriptStore: &compactionInterleavedStore{Transcript: sessionStore.Transcript, beforeSuffix: func() {
		last.Content = "corrected fact"
		_, err := storetest.ReplaceMessage(t.Context(), sessionStore.Transcript, sess.ID, last.ID, last)
		testutil.FailErr(t, "edit covered prefix", err)
		testutil.FailErr(t, "append newer suffix", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
			api.Message{ID: "suffix", Role: api.MessageRoleUser, Content: "continue with the correction"}))
	}}}
	reader := compactionReader{transcript: history.transcriptStore, compaction: history.compactionStore}
	if _, _, _, _, _, err := reader.loadPage(t.Context(), sess, requireHistoryBudget(t, history, sess), false); err == nil {
		t.Fatal("accepted stale prefix because the newer suffix advanced the source sequence")
	}
	current, err := sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "read final generation", err)
	if current.CompactionGeneration != 1 {
		t.Fatalf("stale snapshot advanced generation to %d", current.CompactionGeneration)
	}
}

func TestCompactionMultiPageSuffixDetectsEditAndAppendBetweenPages(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	total := UncompactedLimit + 5
	msgs := make([]api.Message, 0, total)
	for i := range total {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("msg-%03d", i+1),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("page message %d", i+1),
		})
	}
	testutil.FailErr(t, "seed multi-page transcript", sessionStore.Transcript.AppendMessages(ctx, sess.ID, msgs...))
	seeded, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read seeded transcript", err)
	firstRow := seeded[0]

	pageCalls := 0
	wrapped := &compactionInterleavedStore{
		Transcript: sessionStore.Transcript,
		beforeSuffix: func() {
			pageCalls++
			if pageCalls != 2 {
				return
			}
			edited := firstRow
			edited.Content = "edited after page 1"
			_, updateErr := storetest.ReplaceMessage(ctx, sessionStore.Transcript, sess.ID, edited.ID, edited)
			testutil.FailErr(t, "edit page-1 row before page 2", updateErr)
			testutil.FailErr(t, "append newer row before page 2", sessionStore.Transcript.AppendMessages(ctx, sess.ID,
				api.Message{ID: "msg-appended-between-pages", Role: api.MessageRoleUser, Content: "new tail row"}))
		},
	}

	reader := compactionReader{transcript: wrapped, compaction: sessionStore.Compaction}
	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow = (UncompactedLimit + 64) * 512
	if _, _, _, _, _, err := reader.loadPage(ctx, sess, cfg, false); err == nil {
		t.Fatalf("multi-page loadPage succeeded after page-1 edit and append (pageCalls=%d), want error", pageCalls)
	}
	if pageCalls < 2 {
		t.Fatalf("expected at least 2 suffix page reads to test inter-page mutation, got %d", pageCalls)
	}
}

type compactionWindowHook struct {
	Transcript
	before func(messageview.MessageWindow)
}

func (s *compactionWindowHook) ReadMessageWindow(ctx context.Context, id string, window messageview.MessageWindow) ([]api.Message, error) {
	s.before(window)
	return s.Transcript.ReadMessageWindow(ctx, id, window)
}

// One tool group fills the bounded window and a whole completion page; its last
// result arrives just before the final page is read.
func TestCompactionToolGroupCompletionRechecksEveryEarlierRow(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow = (UncompactedLimit + 64) * 512
	windowRows := canonicalTailBounds(cfg).maxRows
	seededRows := windowRows + UncompactedLimit
	for _, tc := range []struct {
		name      string
		editedRow int
		wantError bool
	}{
		{name: "only the last result arrives", editedRow: -1},
		{name: "row of the bounded window edited", editedRow: 5, wantError: true},
		{name: "row of the first completion page edited", editedRow: windowRows + 5, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			result := func(i int) api.Message {
				return api.Message{
					ID: fmt.Sprintf("result-%03d", i), Role: api.MessageRoleTool, Content: "done",
					ToolResult: &api.ToolResult{ToolCallID: fmt.Sprintf("call-%03d", i), Tool: "read", Content: "done"},
				}
			}
			calls := api.Message{ID: "calls", Role: api.MessageRoleAssistant, Content: "reading"}
			msgs := make([]api.Message, 1, seededRows)
			for i := 1; i <= seededRows; i++ {
				calls.ToolCalls = append(calls.ToolCalls, api.ToolCall{ID: fmt.Sprintf("call-%03d", i), Name: "read"})
				if i < seededRows {
					msgs = append(msgs, result(i))
				}
			}
			msgs[0] = calls
			testutil.FailErr(t, "seed tool group without its last result", sessionStore.Transcript.AppendMessages(ctx, sess.ID, msgs...))
			seeded, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "read seeded transcript", err)
			lastSeeded := seeded[len(seeded)-1].Ord

			finalPage := false
			wrapped := &compactionWindowHook{Transcript: sessionStore.Transcript, before: func(window messageview.MessageWindow) {
				if finalPage || window.AfterOrd != lastSeeded {
					return
				}
				finalPage = true
				if tc.editedRow >= 0 {
					edited := seeded[tc.editedRow]
					edited.Content = "corrected"
					_, updateErr := storetest.ReplaceMessage(ctx, sessionStore.Transcript, sess.ID, edited.ID, edited)
					testutil.FailErr(t, "edit an already read row", updateErr)
				}
				testutil.FailErr(t, "append the last result", sessionStore.Transcript.AppendMessages(ctx, sess.ID, result(seededRows)))
			}}
			reader := compactionReader{transcript: wrapped, compaction: sessionStore.Compaction}
			page, _, _, _, _, err := reader.loadPage(ctx, sess, cfg, false)
			if !finalPage {
				t.Fatalf("the group was completed without a second completion page (err=%v)", err)
			}
			if tc.wantError {
				if err == nil {
					t.Fatal("accepted a row that was edited after it was read")
				}
				return
			}
			testutil.FailErr(t, "load a group whose last result arrived while reading", err)
			if len(page) != seededRows+1 || page[len(page)-1].ID != result(seededRows).ID {
				t.Fatalf("completed group has %d rows, want %d ending in its last result", len(page), seededRows+1)
			}
		})
	}
}

func TestCompactionMultiPageSuffixLoadsWhenEarlierRowEditedBeforeRead(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Seed a compacted prefix plus more than one page of newer rows.
	prefixCount := 3
	newerCount := UncompactedLimit + 5
	msgs := make([]api.Message, 0, prefixCount+newerCount)
	for i := range prefixCount + newerCount {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("pre-edit-msg-%03d", i+1),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("message %d", i+1),
		})
	}
	testutil.FailErr(t, "seed prefix and multi-page suffix", sessionStore.Transcript.AppendMessages(ctx, sess.ID, msgs...))
	seeded, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read seeded transcript", err)
	prefixLast := seeded[prefixCount-1]
	testutil.FailErr(t, "publish compaction view on prefix", sessionStore.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: prefixLast.Ord,
		CoveredThroughID:  prefixLast.ID,
		SourceSeq:         prefixLast.Seq,
		Messages:          []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: "compacted prefix"}},
	}))

	// Edit a compacted row AFTER more than one page of newer rows, before the read starts.
	edited := seeded[0]
	edited.Content = "edited compacted row before read"
	_, err = storetest.ReplaceMessage(ctx, sessionStore.Transcript, sess.ID, edited.ID, edited)
	testutil.FailErr(t, "edit compacted row before read", err)

	reader := compactionReader{transcript: sessionStore.Transcript, compaction: sessionStore.Compaction}
	suffix, _, err := reader.readBoundedSuffix(ctx, sess.ID, prefixLast.Ord, tailWindowBounds{maxRows: newerCount + 10})
	testutil.FailErr(t, "read multi-page suffix after pre-read edit to earlier compacted row", err)
	if len(suffix) != newerCount {
		t.Fatalf("suffix length = %d, want %d", len(suffix), newerCount)
	}
	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow = (UncompactedLimit + 64) * 512
	loaded, _, _, _, _, err := reader.loadPage(ctx, sess, cfg, false)
	testutil.FailErr(t, "load multi-page history after pre-read edit to compacted row", err)
	if len(loaded) < UncompactedLimit+1 {
		t.Fatalf("loaded %d rows, want > %d", len(loaded), UncompactedLimit)
	}
	if loaded[0].Content != "edited compacted row before read" {
		t.Fatalf("loaded[0].Content = %q, want edited content", loaded[0].Content)
	}
}

func TestCompactionMultiPageSuffixLoadsWhenFirstPageExceedsLagLimitBehindClock(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "compaction-lag.db")
	testdbseed.InsertSession(t, database, "lag-session", testdbseed.DefaultProjectID)
	sessionStore := store.NewSQL(database)
	sess, err := sessionStore.Sessions.Get(ctx, "lag-session")
	testutil.FailErr(t, "get lag session", err)

	total := UncompactedLimit + 5
	msgs := make([]api.Message, 0, total)
	for i := range total {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("lag-msg-%03d", i+1),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("lag message %d", i+1),
		})
	}
	testutil.FailErr(t, "seed multi-page transcript", sessionStore.Transcript.AppendMessages(ctx, sess.ID, msgs...))

	// Advance the session transcript clock more than MaxCompactionRevisionLag ahead of page 1.
	advancedSeq := int64(total) + messageview.MaxCompactionRevisionLag + 100
	_, err = database.ExecContext(ctx, "UPDATE sessions SET transcript_seq = ? WHERE id = ?", advancedSeq, sess.ID)
	testutil.FailErr(t, "advance session transcript clock beyond lag limit", err)

	reader := compactionReader{transcript: sessionStore.Transcript, compaction: sessionStore.Compaction}
	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow = (UncompactedLimit + 64) * 512
	loaded, _, _, _, _, err := reader.loadPage(ctx, sess, cfg, false)
	testutil.FailErr(t, "load multi-page history with first page >4096 behind clock", err)
	if len(loaded) != total {
		t.Fatalf("loaded %d rows, want %d", len(loaded), total)
	}
}

func TestPersistedCompactionViewRestoresRetainedReasoning(t *testing.T) {
	database := testdbfixture.Open(t, "reasoning-view.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(database)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append continuation", st.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "call", Role: api.MessageRoleAssistant, Content: "read", ToolCalls: []api.ToolCall{{ID: "tool", Name: "read"}}, ModelReasoning: &api.ModelReasoning{ProviderID: "p", Model: "m", Text: "private"}},
		api.Message{ID: "result", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "tool", Tool: "read", Content: "source"}}))
	canonical, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical continuation", err)
	last := canonical[len(canonical)-1]
	testutil.FailErr(t, "store compacted view", st.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{Generation: 1, CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq, Messages: canonical}))
	st = store.NewSQL(database)
	view, ok, err := st.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "reload request view", err)
	if !ok || view.Messages[0].ModelReasoning != nil {
		t.Fatal("view duplicated private replay storage")
	}
	sess, err = st.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload generation", err)
	history := &Service{sessionStore: st.Sessions, transcriptStore: st.Transcript, compactionStore: st.Compaction}
	sess.CompactionGeneration = 0
	loaded, err := history.Load(t.Context(), sess)
	testutil.FailErr(t, "load retained canonical replay", err)
	if sess.CompactionGeneration != view.Generation {
		t.Fatal("bounded load did not adopt the published generation")
	}
	out := history.ApplyView(t.Context(), sess, loaded)
	if len(out) != 2 || out[0].ModelReasoning == nil || out[0].ModelReasoning.Text != "private" {
		t.Fatal("request view lost canonical continuation")
	}
}

func TestContextScaledCanonicalPagingAndTokenBounds(t *testing.T) {
	largeCfg := compaction.DefaultCompactionConfig()
	// maxRows = 600 (> UncompactedLimit = 256)
	largeCfg = limitstest.Budget(t, largeCfg, limitstest.Window{Tokens: 512 * 600, HardCeilingPct: 65, TargetPct: 33})
	svc, sessionStore := newCompactionManager(t, largeCfg)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	rows := make([]api.Message, 320)
	for i := range rows {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		rows[i] = api.Message{ID: fmt.Sprintf("msg-%d", i), Role: role, Content: "short observation"}
	}
	testutil.FailErr(t, "append 320 rows", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	sess, err = sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get session", err)
	loaded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "load 320 rows on large receiver", err)
	if len(loaded) != 320 || loaded[0].Ord != 1 || loaded[len(loaded)-1].Ord != 320 {
		t.Fatalf("expected all 320 rows via paged backward windows, got len=%d firstOrd=%d", len(loaded), loaded[0].Ord)
	}

	tightCfg := compaction.DefaultCompactionConfig()
	tightCfg = limitstest.Budget(t, tightCfg, limitstest.Window{Tokens: 16384, TriggerPct: 4, HardCeilingPct: 4, TargetPct: 2})
	svc.SetCompactor(compaction.NewSimpleCompactor(tightCfg, llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "summary"}))
	bounded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "load token-bounded tail on small receiver", err)
	if len(bounded) >= 320 || len(bounded) == 0 || bounded[0].ID != "host-history-coverage" {
		t.Fatalf("expected token-bounded tail with coverage notice, got len=%d", len(bounded))
	}
}

func TestSmallToLargeReceiverRestoresCanonicalHistory(t *testing.T) {
	smallCfg := compaction.DefaultCompactionConfig()
	smallCfg.Enabled = true
	smallCfg = limitstest.Budget(t, smallCfg, limitstest.Window{Tokens: 4000, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 22})
	smallCfg.KeepRecentMessages = 2
	smallCfg.ChunkTokenThreshold = 100000
	svc, sessionStore := newCompactionManager(t, smallCfg)

	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	block := strings.Repeat("word ", 120) // ~150 tokens each
	var seed []api.Message
	for i := 1; i <= 20; i++ {
		role := api.MessageRoleUser
		if i%2 == 0 {
			role = api.MessageRoleAssistant
		}
		seed = append(seed, api.Message{
			ID:      fmt.Sprintf("m-%d", i),
			Role:    role,
			Content: fmt.Sprintf("canonical message %d: %s", i, block),
		})
	}
	testutil.FailErr(t, "append seed", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, seed...))
	_, err = svc.ForceCompact(t.Context(), sess.ID)
	testutil.FailErr(t, "force compact on small receiver", err)
	// Scheduled synthesis enriches the published view asynchronously; drain it
	// so the projections below compare against one settled view.
	testutil.FailErr(t, "drain scheduled synthesis", svc.Runner.WaitContext(t.Context()))

	sess, err = sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get compacted session", err)
	smallView := appliedView(t, svc, sessionStore.Sessions, sessionStore.Transcript, sessionStore.Compaction, sess.ID)
	if len(smallView) >= len(seed) {
		t.Fatalf("expected small receiver view to be compacted, got %d rows", len(smallView))
	}
	loaded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "load foreground history", err)
	foreground := svc.ApplyView(t.Context(), sess, loaded)
	generation := sess.CompactionGeneration
	prepared, err := svc.Project(t.Context(), sess)
	testutil.FailErr(t, "project prepared history", err)
	if !reflect.DeepEqual(prepared, foreground) {
		t.Fatal("prepared history differs from the foreground compaction projection")
	}
	if sess.CompactionGeneration != generation {
		t.Fatal("preparation changed the supplied session generation")
	}

	// Switch to a medium receiver whose TargetTokens fits a larger suffix (partial restoration).
	midCfg := smallCfg
	midCfg = limitstest.Budget(t, midCfg, limitstest.Window{Tokens: 32000, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 6})
	svc.SetCompactor(compaction.NewSimpleCompactor(midCfg, llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "summary"}))
	midLoaded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "load on medium receiver", err)
	midView := svc.ApplyView(t.Context(), sess, midLoaded)
	if len(midView) <= len(smallView) || len(midView) >= len(seed) {
		t.Fatalf("expected partial canonical restoration on medium receiver: small=%d mid=%d full=%d", len(smallView), len(midView), len(seed))
	}

	// Switch to a large receiver whose TargetTokens fits all 20 canonical messages (full restoration).
	largeCfg := smallCfg
	largeCfg = limitstest.Budget(t, largeCfg, limitstest.Window{Tokens: 200000, TriggerPct: 60, HardCeilingPct: 75, TargetPct: 25})
	svc.SetCompactor(compaction.NewSimpleCompactor(largeCfg, llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "summary"}))
	largeLoaded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "load on large receiver", err)
	largeView := svc.ApplyView(t.Context(), sess, largeLoaded)
	if len(largeView) != len(seed) || largeView[0].ID != "m-1" || largeView[len(largeView)-1].ID != "m-20" {
		t.Fatalf("expected full canonical restoration on large receiver, got len=%d first=%s", len(largeView), largeView[0].ID)
	}
}

func TestBackgroundCompactionSkipsUnsettledLiveDraftTail(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 4000, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 22})
	cfg.KeepRecentMessages = 2
	svc, sessionStore := newCompactionManager(t, cfg)

	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	block := strings.Repeat("word ", 120)
	var rows []api.Message
	for i := 1; i <= 16; i++ {
		role := api.MessageRoleUser
		if i%2 == 0 {
			role = api.MessageRoleAssistant
		}
		rows = append(rows, api.Message{
			ID:      fmt.Sprintf("settled-%d", i),
			Role:    role,
			Content: fmt.Sprintf("canonical message %d: %s", i, block),
		})
	}
	rows = append(rows,
		api.Message{
			ID:          "live-draft",
			Role:        api.MessageRoleAssistant,
			Content:     "streaming draft",
			Visibility:  api.MessageVisibilityInternal,
			DraftStatus: api.DraftStatusLive,
		},
		api.Message{
			ID:           "draft-nudge",
			Role:         api.MessageRoleUser,
			Content:      "guidance",
			Origin:       api.MessageOriginHost,
			Authority:    api.ContentAuthoritySystem,
			Visibility:   api.MessageVisibilityInternal,
			HostSignalID: "draft-recovery:live-draft:invest-citations",
		},
	)
	testutil.FailErr(t, "append rows with live draft", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, rows...))

	svc.Schedule(t.Context(), sess)
	testutil.FailErr(t, "drain scheduled synthesis", svc.Runner.WaitContext(t.Context()))

	view, ok, err := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get compaction view before draft settles", err)
	if !ok || view == nil {
		t.Fatal("expected compaction view to be published")
	}
	if view.CoveredThroughID != "settled-16" {
		t.Fatalf("expected compaction view coverage to stop at settled-16, got %s (ord=%d)", view.CoveredThroughID, view.CoveredThroughOrd)
	}

	committed := api.Message{
		ID:          "live-draft",
		Role:        api.MessageRoleAssistant,
		Content:     "final settled report",
		Kind:        api.MessageKindCompletionReport,
		Visibility:  api.MessageVisibilityTranscript,
		DraftStatus: api.DraftStatusCommitted,
	}
	_, err = storetest.ReplaceMessage(t.Context(), sessionStore.Transcript, sess.ID, committed.ID, committed)
	testutil.FailErr(t, "commit live draft", err)

	viewAfter, okAfter, err := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get compaction view after draft settles", err)
	if !okAfter || viewAfter == nil {
		t.Fatal("committing the trailing live draft invalidated the published compaction view")
	}
	current, err := sessionStore.Compaction.CompactionViewCurrent(t.Context(), sess.ID, viewAfter.CoveredThroughOrd, viewAfter.CoveredThroughID, viewAfter.SourceSeq)
	testutil.FailErr(t, "check compaction view current after draft settles", err)
	if !current {
		t.Fatal("expected compaction view to remain current after settling trailing live draft")
	}
}
