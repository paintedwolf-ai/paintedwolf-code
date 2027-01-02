package history

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

var recordedObservation = regexp.MustCompile(`obs-\d{3}`)

// pageSummarizer states which observations each page held and counts how often
// each observation was paid for.
type pageSummarizer struct {
	mu    sync.Mutex
	paid  map[string]int
	pages [][]string
	// repeated is a finding that every page states again.
	repeated string
}

func (m *pageSummarizer) Summarize(_ context.Context, _, page string, _ int) (string, error) {
	seen := recordedObservation.FindAllString(page, -1)
	slices.Sort(seen)
	seen = slices.Compact(seen)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paid == nil {
		m.paid = map[string]int{}
	}
	for _, name := range seen {
		m.paid[name]++
	}
	m.pages = append(m.pages, seen)
	facts := make([]string, 0, 8)
	for i := range 8 {
		facts = append(facts, fmt.Sprintf("page %03d finding %d %s", len(m.pages), i, strings.Repeat("detail ", 15)))
	}
	if m.repeated != "" {
		facts[len(facts)-1] = m.repeated
	}
	raw, err := json.Marshal(map[string][]string{"facts": facts, "completed": {}, "reacquire": {}})
	return string(raw), err
}

func (m *pageSummarizer) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paid, m.pages = nil, nil
}

type summarizedChat struct {
	svc   *Service
	store *store.Repositories
	id    string
	model *pageSummarizer
	next  int
	// compactor is configured as the chat's own.
	compactor *compaction.SimpleCompactor
}

func newSummarizedChat(t *testing.T) *summarizedChat {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := limitstest.Budget(t, compaction.DefaultCompactionConfig(), limitstest.Window{Tokens: 32768})
	cfg.SummaryInputTokens = 4096
	cfg.MaxContinuationSources = 20
	svc, data, sess := newTurnSession(t, cfg)
	svc.recordsReadable = func(context.Context, *api.Session) bool { return true }
	model := &pageSummarizer{}
	compactor := compaction.NewSimpleCompactor(cfg, model)
	svc.SetCompactor(compactor)
	return &summarizedChat{svc: svc, store: data, id: sess.ID, model: model, compactor: compactor}
}

func (c *summarizedChat) work(t *testing.T, exchanges int) {
	t.Helper()
	for range exchanges {
		rows := turnExchange(c.next, fmt.Sprintf("obs-%03d %s", c.next, strings.Repeat("recorded output ", 70)))
		if c.next%5 == 0 {
			rows = append([]api.Message{{ID: fmt.Sprintf("request-%d", c.next), Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
				Authority: api.ContentAuthorityUser, Content: fmt.Sprintf("Do step %d", c.next)}}, rows...)
		}
		testutil.FailErr(t, "append exchange", c.store.Transcript.AppendMessages(t.Context(), c.id, rows...))
		c.next++
	}
}

func (c *summarizedChat) shorten(t *testing.T) *store.CompactionView {
	t.Helper()
	before, _, err := c.store.Compaction.GetCompactionView(t.Context(), c.id)
	testutil.FailErr(t, "read view before shortening", err)
	c.svc.runBackgroundCompaction(t.Context(), c.id)
	testutil.FailErr(t, "wait for shortening", c.svc.Runner.WaitContext(t.Context()))
	view, ok, err := c.store.Compaction.GetCompactionView(t.Context(), c.id)
	testutil.FailErr(t, "read shortened view", err)
	if !ok || view.Continuation == nil || before != nil && view.Continuation.ThroughOrd <= before.Continuation.ThroughOrd {
		t.Fatalf("history was not shortened further: %+v", view)
	}
	return view
}

func (c *summarizedChat) record(t *testing.T) string {
	t.Helper()
	sess, err := c.store.Sessions.Get(t.Context(), c.id)
	testutil.FailErr(t, "read chat", err)
	for _, row := range loadProjected(t, c.svc, sess) {
		if messageview.IsCompactionSummary(row.ContentParts) {
			return row.Content
		}
	}
	t.Fatal("request carries no continuation record")
	return ""
}

func (c *summarizedChat) rewrite(t *testing.T, id string, change func(*api.Message)) {
	t.Helper()
	row, err := c.store.Transcript.GetMessage(t.Context(), c.id, id)
	testutil.FailErr(t, "read recorded row", err)
	change(&row)
	_, err = storetest.ReplaceMessage(t.Context(), c.store.Transcript, c.id, id, row)
	testutil.FailErr(t, "rewrite recorded row", err)
}

// endBackgroundCommand attaches what a detached command changed after its call
// returned.
func endBackgroundCommand(row *api.Message) {
	result := *row.ToolResult
	changed := true
	result.FilesChanged = &changed
	result.FileEdits = []api.FileEditSnapshot{{RootID: "root", Path: "late.txt", After: "written later"}}
	row.ToolResult = &result
}

func TestEveryCoveredPageIsSummarizedOnceAndReachesTheRequest(t *testing.T) {
	chat := newSummarizedChat(t)
	for round := range 4 {
		chat.work(t, 60)
		view := chat.shorten(t)
		if record := view.Continuation; record.SummaryThroughOrd != record.ThroughOrd || record.UnsummarizedGapOrd != 0 {
			t.Fatalf("round %d: every offered row was summarized, yet coverage ends at %d of %d with gap %d",
				round, record.SummaryThroughOrd, record.ThroughOrd, record.UnsummarizedGapOrd)
		}
		text := chat.record(t)
		for page := range chat.model.pages {
			if name := fmt.Sprintf("page %03d ", page+1); !strings.Contains(text, name) {
				t.Fatalf("round %d: request lost what %sreported:\n%s", round, name, text)
			}
		}
		if row, err := chat.store.Transcript.GetMessage(t.Context(), chat.id, "result-0"); err != nil || row.Ord > view.Continuation.ThroughOrd {
			t.Fatalf("first result is not summarized: %v", err)
		}
		chat.rewrite(t, "result-0", endBackgroundCommand)
		chat.rewrite(t, fmt.Sprintf("result-%d", chat.next-20), endBackgroundCommand)
		if after := chat.record(t); after != text {
			t.Fatalf("round %d: a command that ended later changed the record", round)
		}
	}
	for name, times := range chat.model.paid {
		if times != 1 {
			t.Errorf("%s was summarized %d times", name, times)
		}
	}
}

func TestACorrectedRowOutdatesOnlyItsOwnPage(t *testing.T) {
	for _, where := range []string{"summarized", "kept"} {
		t.Run(where, func(t *testing.T) {
			chat := newSummarizedChat(t)
			chat.model.repeated = "a finding stated on every page"
			chat.work(t, 60)
			chat.shorten(t)
			pages := len(chat.model.pages)
			first := chat.model.pages[0]
			chat.model.reset()
			id := "result-0"
			if where == "kept" {
				id = fmt.Sprintf("result-%d", chat.next-2)
			}
			chat.rewrite(t, id, func(row *api.Message) {
				result := *row.ToolResult
				result.Content = "obs-900 corrected"
				row.Content, row.ToolResult = result.Content, &result
			})
			text := chat.record(t)
			if stale := strings.Contains(text, "page 001 "); stale == (where == "summarized") {
				t.Fatalf("facts of the first page shown = %t", stale)
			}
			if stale := strings.Contains(text, chat.model.repeated); stale == (where == "summarized") {
				t.Fatalf("finding that also rests on the first page shown = %t", stale)
			}
			for page := 2; page <= pages; page++ {
				if !strings.Contains(text, fmt.Sprintf("page %03d ", page)) {
					t.Fatalf("correcting one row lost the facts of page %d", page)
				}
			}
			chat.svc.runBackgroundCompaction(t.Context(), chat.id)
			testutil.FailErr(t, "wait for repaired summary", chat.svc.Runner.WaitContext(t.Context()))
			for name := range chat.model.paid {
				if name != "obs-900" && !slices.Contains(first, name) {
					t.Errorf("%s was paid for again", name)
				}
			}
			if where == "summarized" && chat.model.paid["obs-900"] != 1 {
				t.Errorf("corrected row was summarized %d times, want once", chat.model.paid["obs-900"])
			}
		})
	}
}

// A record stored without its own room keeps to what its cut left, whichever
// way a replacement is published.
func TestEveryReplacementKeepsToTheRoomOfTheCut(t *testing.T) {
	for _, way := range []string{"summary", "repair"} {
		t.Run(way, func(t *testing.T) {
			chat := newSummarizedChat(t)
			chat.work(t, 120)
			seed := *chat.shorten(t)
			full := seed.TokensAfter
			const room = 400
			minimum := chat.compactor.Config().SessionMinSavingsTokens
			seed.Continuation = messageview.CloneContinuation(seed.Continuation)
			seed.Continuation.RenderTokens = 0
			seed.Messages = slices.Clone(seed.Messages)
			row := &seed.Messages[compactionSummaryIndex(seed.Messages)]
			row.Content = "Earlier record."
			row.ContentParts = []api.MessageContentPart{{Content: row.Content, Source: api.ContentSourceCompactionSummary}}
			seed.TokensAfter = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(seed.Messages))
			seed.TokensBefore = seed.TokensAfter + minimum + room
			if full <= seed.TokensAfter+room {
				t.Fatalf("the whole record takes %d tokens and would fit anyway", full-seed.TokensAfter)
			}
			if way == "summary" {
				testutil.FailErr(t, "fit summary", fitSynthesisProjection(t.Context(), chat.compactor, &seed, seed.Continuation))
			} else {
				seed.Generation++
				testutil.FailErr(t, "publish stored view", chat.store.Compaction.PutCompactionView(t.Context(), chat.id, seed))
				chat.rewrite(t, fmt.Sprintf("result-%d", chat.next-2), func(row *api.Message) {
					result := *row.ToolResult
					result.Content = "corrected"
					row.Content, row.ToolResult = result.Content, &result
				})
				chat.record(t)
				view, ok, err := chat.store.Compaction.GetCompactionView(t.Context(), chat.id)
				testutil.FailErr(t, "read repaired view", err)
				if !ok || view.Generation != seed.Generation+1 {
					t.Fatalf("the view was not repaired: %+v", view)
				}
				seed = *view
			}
			if limit := seed.TokensBefore - minimum; seed.TokensAfter > limit {
				t.Fatalf("the replacement takes %d tokens, the cut left room for %d", seed.TokensAfter, limit)
			}
		})
	}
}
