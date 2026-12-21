package history

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type virtualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*virtualTimer
}

type virtualTimer struct {
	at   time.Time
	fire func()
	dead bool
}

func newVirtualClock() *virtualClock { return &virtualClock{now: time.Unix(1_000_000, 0)} }

func (c *virtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *virtualClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &virtualTimer{at: c.now.Add(d), fire: f}
	c.timers = append(c.timers, timer)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		live := !timer.dead
		timer.dead = true
		return live
	}
}

func (c *virtualClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*virtualTimer
	for _, timer := range c.timers {
		if !timer.dead && !timer.at.After(c.now) {
			timer.dead = true
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.fire()
	}
}

// pending lists live timers as delays from now.
func (c *virtualClock) pending() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, timer := range c.timers {
		if !timer.dead {
			out = append(out, timer.at.Sub(c.now))
		}
	}
	return out
}

func summaryAnswer(facts ...string) (string, error) {
	raw, err := json.Marshal(map[string][]string{"facts": facts, "completed": {}, "reacquire": {}})
	return string(raw), err
}

// scriptedProvider answers each summarizer call from a script; the last entry repeats.
type scriptedProvider struct {
	mu      sync.Mutex
	calls   int
	script  []func() (string, error)
	entered chan struct{}
	release chan struct{}
}

func (p *scriptedProvider) Summarize(ctx context.Context, _, _ string, _ int) (string, error) {
	p.mu.Lock()
	p.calls++
	step := p.script[min(p.calls, len(p.script))-1]
	entered, release := p.entered, p.release
	p.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return step()
}

func (p *scriptedProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// answerUnproductive is valid output as long as the page it would replace.
func answerUnproductive() (string, error) {
	facts := make([]string, 8)
	for i := range facts {
		facts[i] = fmt.Sprintf("Clue %d. %s", i, strings.Repeat("A retained fact. ", 9))
	}
	return summaryAnswer(facts...)
}

func answerShort() (string, error) { return summaryAnswer("Short.") }

func failWith(err error) func() (string, error) {
	return func() (string, error) { return "", err }
}

// scanCountingStore counts page loads: admission never reads the published view.
type scanCountingStore struct {
	Compaction
	mu    sync.Mutex
	scans int
}

func (s *scanCountingStore) GetCompactionView(ctx context.Context, id string) (*store.CompactionView, bool, error) {
	s.mu.Lock()
	s.scans++
	s.mu.Unlock()
	return s.Compaction.GetCompactionView(ctx, id)
}

func (s *scanCountingStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scans
}

type attemptFixture struct {
	svc      *Service
	sqlStore *store.Repositories
	sess     *api.Session
	clock    *virtualClock
	provider *scriptedProvider
	scans    *scanCountingStore
}

// attemptConfig puts every page under pressure: the trigger is 1% of the
// window, below the cold-start reserve any unobserved session projects. A
// smaller window renders continuations compactly, which lets the deterministic
// page shrink the seeded one; at this window only a summarizer could. The
// ceiling stays near 2,000 tokens, so fitting a long history must trim it.
func attemptConfig(t *testing.T) compaction.CompactionConfig {
	cfg := compaction.DefaultCompactionConfig()
	cfg.KeepRecentMessages, cfg.SessionMinSavingsTokens = 1, 1
	cfg.ChunkTokenThreshold = 1_000_000
	return limitstest.Budget(t, cfg, limitstest.Window{Tokens: compaction.DetailedContinuationWindow, TriggerPct: 1, HardCeilingPct: 12, TargetPct: 1})
}

func newAttemptFixture(t *testing.T, script ...func() (string, error)) *attemptFixture {
	t.Helper()
	cfg := attemptConfig(t)
	svc, sqlStore := newCompactionManager(t, cfg)
	provider := &scriptedProvider{script: script}
	svc.SetCompactor(compaction.NewSimpleCompactor(cfg, provider))
	clock := newVirtualClock()
	svc.Runner.attempts.clock = clock
	scans := &scanCountingStore{Compaction: sqlStore.Compaction}
	svc.compactionStore = scans
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	f := &attemptFixture{svc: svc, sqlStore: sqlStore, sess: sess, clock: clock, provider: provider, scans: scans}
	t.Cleanup(func() {
		svc.Runner.Stop()
		testutil.FailErr(t, "drain compaction", svc.Runner.WaitContext(context.Background()))
	})
	return f
}

// seedRejectablePage publishes a continuation as long as the page behind it, so the
// deterministic baseline rejects the page and only a summarizer could shrink it.
func (f *attemptFixture) seedRejectablePage(t *testing.T) {
	t.Helper()
	prior := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 200_000, ThroughOrd: 1, SummaryThroughOrd: 1}
	for range 8 {
		prior.Summary.Facts = append(prior.Summary.Facts, messageview.ContinuationSummaryItem{Text: strings.Repeat("earlier clue ", 12), StartOrd: 1, EndOrd: 1})
	}
	text, err := compaction.RenderContinuation(t.Context(), prior, false, 0)
	testutil.FailErr(t, "render continuation", err)
	summary := api.Message{ID: "previous", Role: api.MessageRoleAssistant, Content: text,
		ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: text}}}
	testutil.FailErr(t, "append covered row", f.sqlStore.Transcript.AppendMessages(t.Context(), f.sess.ID, summary))
	rows, err := f.sqlStore.Transcript.GetMessages(t.Context(), f.sess.ID)
	testutil.FailErr(t, "read covered row", err)
	covered := rows[len(rows)-1]
	summary.Ord = covered.Ord
	testutil.FailErr(t, "publish view", f.sqlStore.Compaction.PutCompactionView(t.Context(), f.sess.ID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: covered.Ord, CoveredThroughID: covered.ID, SourceSeq: covered.Seq,
		Continuation: prior, Messages: []api.Message{summary}}))
	testutil.FailErr(t, "append page", f.sqlStore.Transcript.AppendMessages(t.Context(), f.sess.ID,
		api.Message{ID: "observation", Role: api.MessageRoleAssistant, Content: strings.Repeat("new clue ", 12)},
		api.Message{ID: "request", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Continue."}))
}

// schedule runs one background pass and whatever synthesis it started.
func (f *attemptFixture) schedule(t *testing.T) {
	t.Helper()
	sess, err := f.sqlStore.Sessions.Get(t.Context(), f.sess.ID)
	testutil.FailErr(t, "read session", err)
	f.svc.Schedule(t.Context(), sess)
	f.settle(t)
}

func (f *attemptFixture) awaitProvider(t *testing.T) {
	t.Helper()
	drained := make(chan error, 1)
	ctx := t.Context()
	go func() { drained <- f.svc.Runner.WaitContext(ctx) }()
	if err := testutil.WaitForStart(t, "synthesis provider", f.provider.entered, drained); err != nil {
		cfg := f.svc.compactionConfig(t.Context(), f.sess)
		t.Fatalf("%v (window=%d trigger=%d target=%d calls=%d)", err, cfg.ModelContextWindow, cfg.CompactionTriggerTokens(), cfg.TargetTokens, f.provider.count())
	}
}

func (f *attemptFixture) settle(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "wait for synthesis", f.drain(t.Context()))
}

func (f *attemptFixture) drain(ctx context.Context) error {
	for range 3 {
		f.svc.Runner.Wait()
		if err := f.svc.Runner.Synthesis.WaitContext(ctx); err != nil {
			return err
		}
	}
	return nil
}

// awaitSynthesis returns once a summarizer call is blocked on f.provider.release,
// and fails if the scheduled work settles without making one.
func (f *attemptFixture) awaitSynthesis(t *testing.T) {
	t.Helper()
	settled := make(chan error, 1)
	ctx := t.Context()
	go func() { settled <- f.drain(ctx) }()
	select {
	case <-f.provider.entered:
	case err := <-settled:
		t.Fatalf("work settled without starting synthesis (%v): %s", err, f.budget(t))
	}
}

// budget describes the resolved budget the scheduled work ran under.
func (f *attemptFixture) budget(t *testing.T) string {
	t.Helper()
	sess, err := f.sqlStore.Sessions.Get(t.Context(), f.sess.ID)
	testutil.FailErr(t, "read session", err)
	cfg := f.svc.compactionConfig(t.Context(), sess)
	return fmt.Sprintf("window %d, trigger %d, hard ceiling %d, target %d, unobserved reserve %d, provider calls %d",
		cfg.ModelContextWindow, cfg.CompactionTriggerTokens(), cfg.HardCeilingTokens, cfg.TargetTokens,
		f.svc.BudgetTokens(t.Context(), sess, 0), f.provider.count())
}

func (f *attemptFixture) appendRows(t *testing.T, n int) {
	t.Helper()
	rows := make([]api.Message, n)
	for i := range rows {
		rows[i] = api.Message{Role: api.MessageRoleAssistant, Content: "progress"}
	}
	testutil.FailErr(t, "append rows", f.sqlStore.Transcript.AppendMessages(t.Context(), f.sess.ID, rows...))
}

func (f *attemptFixture) record(t *testing.T) attemptRecord {
	t.Helper()
	record, found := f.svc.Runner.attempts.records.Load(f.sess.ID)
	if !found {
		t.Fatalf("no attempt record: %s", f.budget(t))
	}
	return record
}
