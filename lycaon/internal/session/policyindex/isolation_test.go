package policyindex

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPolicyIndexNonBlockingAndConservativePrefixPromotion(t *testing.T) {
	m, sess, roots := policyFixture(t)
	defer m.Close()
	root := roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "ROOT_POLICY_MUST_LOAD")
	writePolicy(t, root.Path, ".paintedwolf/AGENTS.md", "OVERLAY_POLICY_MUST_LOAD")
	writePolicy(t, root.Path, "sub/AGENTS.md", "NESTED_POLICY_MUST_LOAD")
	m.SetRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}))

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var walkCount atomic.Int32
	m.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		if walkCount.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
	})

	// Foreground Index() must return immediately without blocking on recursive listing.
	if _, ok := m.Index(t.Context(), sess); ok {
		t.Fatal("pending index unexpectedly returned ok=true")
	}
	testutil.AwaitClosed(t, "background index warm started", entered)

	// ResolveCurrent() must resolve mandatory active-root + observed chains directly
	// while the global recursive listing is still held, and conservatively set
	// ActiveRootHasNested=true while pending.
	history := []api.Message{
		{Role: api.MessageRoleUser, ID: "u1", Content: "edit sub/file.go"},
		{
			Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: sess.ProjectID, RootID: root.ID, Path: "sub/file.go", EntryKind: api.NavigationEntryKindFile}}},
			ToolResult:    &api.ToolResult{Tool: "read", ToolCallID: "c1", Invocation: &api.InvocationReceipt{Tool: "read", ToolCallID: "c1"}},
		},
	}
	delivery, err := m.ResolveCurrent(t.Context(), sess, history)
	testutil.FailErr(t, "ResolveCurrent while global listing held", err)
	if !delivery.ActiveRootHasNested {
		t.Fatal("pending nested policy index must conservatively set ActiveRootHasNested=true")
	}
	if len(delivery.Messages) < 3 {
		t.Fatalf("expected root, nested, and overlay policies, got %d messages", len(delivery.Messages))
	}

	// Release the background listing and verify Warm + Index now publish and
	// update ActiveRootHasNested to false (since the lister returned root-only).
	releaseOnce()
	m.Warm(t.Context(), sess)
	if _, ok := m.Index(t.Context(), sess); !ok {
		t.Fatal("expected published index after background warm completed")
	}
	deliveryAfter, err := m.ResolveCurrent(t.Context(), sess, history)
	testutil.FailErr(t, "ResolveCurrent after index published", err)
	if deliveryAfter.ActiveRootHasNested {
		t.Fatal("published root-only index should allow stable-prefix promotion (ActiveRootHasNested=false)")
	}
}

func TestPolicyIndexForgetRetiresSupersededBuildAndBlocksLatePublish(t *testing.T) {
	m, sess, roots := policyFixture(t)
	defer m.Close()
	entered := make(chan struct{})
	canceled := make(chan struct{})
	m.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		// Even if a walker returns non-empty results ignoring ctx.Err, late publish must be blocked.
		return []governance.ResolvedAgentsMD{{Path: "STALE_AGENTS.md"}}, nil
	})

	m.scheduleWarm(t.Context(), sess.ID, roots.roots[0].Path)
	testutil.AwaitClosed(t, "superseded build entered", entered)

	m.Forget(sess.ID)
	testutil.AwaitClosed(t, "superseded build canceled at boundary", canceled)
	m.Close()

	if _, ok := m.publishedState(sess.ID, roots.roots[0].Path); ok {
		t.Fatal("superseded build published late into retired session generation")
	}
}

func TestPolicyIndexForgetReAdmissionAndLateOldCompletion(t *testing.T) {
	m, sess, roots := policyFixture(t)
	defer m.Close()
	rootPath := roots.roots[0].Path

	oldEntered := make(chan struct{})
	oldRelease := make(chan struct{})
	oldReleaseOnce := sync.OnceFunc(func() { close(oldRelease) })
	defer oldReleaseOnce()

	var calls atomic.Int32
	m.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		n := calls.Add(1)
		if n == 1 {
			close(oldEntered)
			<-ctx.Done()
			<-oldRelease
			// Old worker returns stale data ignoring ctx.Err; must NOT overwrite new publication.
			return []governance.ResolvedAgentsMD{{Path: "STALE_OLD.md"}}, nil
		}
		return []governance.ResolvedAgentsMD{{Path: "FRESH_NEW.md"}}, nil
	})

	oldBuild, _ := m.startOrJoinBuild(t.Context(), sess.ID, rootPath)
	testutil.AwaitClosed(t, "old build entered", oldEntered)

	// Forget while old build is in flight, then immediately re-admit the same session ID.
	m.Forget(sess.ID)
	m.Warm(t.Context(), sess)

	// Now let the old canceled build finish late.
	oldReleaseOnce()
	<-oldBuild.done
	if oldBuild.err == nil || oldBuild.state.Indexed() {
		t.Fatalf("canceled old build reported success: err=%v indexed=%v", oldBuild.err, oldBuild.state.Indexed())
	}

	published, ok := m.publishedState(sess.ID, rootPath)
	if !ok {
		t.Fatal("new publication missing after late old completion")
	}
	entries := published.Snapshot()
	if len(entries) != 1 || entries[0].Path != "FRESH_NEW.md" {
		t.Fatalf("published entries = %+v, want [FRESH_NEW.md]", entries)
	}
}

func TestPolicyIndexConcurrentAdmissionAndCloseDrainsBeforeReturn(t *testing.T) {
	m, sess, roots := policyFixture(t)
	rootPath := roots.roots[0].Path

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()

	var starts atomic.Int32
	var drained atomic.Bool
	m.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		if starts.Add(1) == 1 {
			close(entered)
			<-release
			drained.Store(true)
			return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
		}
		return nil, ctx.Err()
	})

	m.scheduleWarm(t.Context(), sess.ID, rootPath)
	testutil.AwaitClosed(t, "admitted build entered", entered)

	closeDone := make(chan struct{})
	go func() {
		m.Close()
		close(closeDone)
	}()

	// Close must NOT return before the admitted worker finishes draining.
	select {
	case <-closeDone:
		if !drained.Load() {
			t.Fatal("Close returned before admitted worker drained")
		}
	default:
	}

	releaseOnce()
	testutil.AwaitClosed(t, "Close drained admitted worker", closeDone)
	if !drained.Load() {
		t.Fatal("admitted worker did not finish before Close returned")
	}

	// No new starts may occur after Close.
	before := starts.Load()
	b, _ := m.startOrJoinBuild(t.Context(), sess.ID, rootPath)
	<-b.done
	if b.err == nil {
		t.Fatal("build admitted after Close unexpectedly succeeded")
	}
	if starts.Load() != before {
		t.Fatalf("worker started after Close: before=%d after=%d", before, starts.Load())
	}
}

type policyFakeTimer struct {
	deadline time.Time
	ch       chan time.Time
	fired    bool
}

type policyFakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*policyFakeTimer
	armed  chan struct{}
}

func newPolicyFakeClock(start time.Time) *policyFakeClock {
	return &policyFakeClock{now: start, armed: make(chan struct{}, 32)}
}

func (c *policyFakeClock) phaseClock() observability.PhaseClock {
	return observability.PhaseClock{
		Now: func() time.Time {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.now
		},
		After: func(d time.Duration) <-chan time.Time {
			c.mu.Lock()
			tm := &policyFakeTimer{deadline: c.now.Add(d), ch: make(chan time.Time, 1)}
			c.timers = append(c.timers, tm)
			c.mu.Unlock()
			select {
			case c.armed <- struct{}{}:
			default:
			}
			return tm.ch
		},
	}
}

func (c *policyFakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var due []*policyFakeTimer
	for _, tm := range c.timers {
		if !tm.fired && !tm.deadline.After(now) {
			tm.fired = true
			due = append(due, tm)
		}
	}
	c.mu.Unlock()
	for _, tm := range due {
		tm.ch <- now
	}
}

func TestColdIndexDoesNotHijackCoordinatorPrepMonitor(t *testing.T) {
	m, sess, roots := policyFixture(t)
	defer m.Close()
	writePolicy(t, roots.roots[0].Path, "AGENTS.md", "ROOT_POLICY")

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	var enteredOnce sync.Once
	m.SetIndexLister(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	clk := newPolicyFakeClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	stalledCh := make(chan observability.PrepPhase, 8)
	baseCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		CallID: "coord-call-1", Role: observability.CallRoleCoordinator, SessionID: sess.ID,
	})
	baseCtx = observability.WithPrepStateObserver(baseCtx, func(st observability.PrepProgressState) {
		if st.Stalled {
			stalledCh <- st.Phase
		}
	})
	prepCtx, mon := observability.BeginPrepProgressMonitorWithClock(baseCtx, observability.PhaseTurnPreparation, clk.phaseClock())
	defer mon.Stop()
	<-clk.armed

	// Active foreground child being monitored.
	fgCtx, fgSpan := observability.BeginBlockingPhase(prepCtx, observability.PhaseHistoryRead, observability.PhaseOwner{}, nil)
	defer fgSpan.End(nil)

	// Cold Index from monitored coordinator WITHOUT pre-starting Warm.
	if _, ok := m.Index(fgCtx, sess); ok {
		t.Fatal("expected cold Index miss before background build completes")
	}
	testutil.AwaitClosed(t, "background policy_index_build entered", entered)

	// Advance 25s (below 30s stall), release background build so it completes,
	// then advance 6s (total 31s from original start): stall must still fire
	// for "history_read" at the original 30s deadline (not reset or relabeled).
	clk.advance(25 * time.Second)
	releaseOnce()
	testutil.WaitFor(t, "background build published", func() bool {
		_, ok := m.publishedState(sess.ID, roots.roots[0].Path)
		return ok
	})
	clk.advance(6 * time.Second)
	select {
	case phase := <-stalledCh:
		if phase != observability.PhaseHistoryRead {
			t.Fatalf("stalled phase = %s, want history_read (background build hijacked monitor)", phase)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected stall callback at original 30s deadline after background build completed")
	}
	// Advance 60s more (total 91s from original start): must cancel at original 90s deadline.
	clk.advance(60 * time.Second)
	select {
	case <-prepCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected prepCtx cancellation at original 90s deadline")
	}
	if _, ok := observability.AsLocalPreparationStalled(context.Cause(prepCtx)); !ok {
		t.Fatalf("expected LocalPreparationStalled cause, got %v", context.Cause(prepCtx))
	}
}

func TestPolicyIndexIdleProjectionReadOnlyAndWithinAssemblyCoherence(t *testing.T) {
	for _, withNested := range []bool{false, true} {
		name := "overlay-without-nested"
		if withNested {
			name = "overlay-with-nested"
		}
		t.Run(name, func(t *testing.T) {
			m, sess, roots := policyFixture(t)
			sess.AgentType = "coordinator"
			t.Cleanup(m.Close)
			root := roots.roots[0].Path
			writePolicy(t, root, "AGENTS.md", "ROOT_POLICY_BASE")
			writePolicy(t, root, ".paintedwolf/AGENTS.md", "OVERLAY_POLICY_BASE")
			if withNested {
				writePolicy(t, root, "sub/AGENTS.md", "NESTED_POLICY_BASE")
			}

			var surveyCalls atomic.Int32
			surveyEntered := make(chan struct{})
			releaseSurvey := make(chan struct{})
			unblockSurvey := sync.OnceFunc(func() { close(releaseSurvey) })
			t.Cleanup(unblockSurvey)
			var enterOnce sync.Once
			m.SetIndexLister(func(ctx context.Context, workspacePath string) ([]governance.ResolvedAgentsMD, error) {
				surveyCalls.Add(1)
				enterOnce.Do(func() { close(surveyEntered) })
				select {
				case <-releaseSurvey:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return governance.ListIndex(ctx, workspacePath)
			})

			eng := prefixAssemblyEngine(t, m)
			const intentMarker = "unique-idle-parity-intent-7741"
			intent := api.Message{
				ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
				Authority: api.ContentAuthorityUser, Content: intentMarker, ContextPinned: true,
			}
			frame, err := prefixCoordCtx{}.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
			testutil.FailErr(t, "build frame", err)

			// 1. Cold idle BuildKnownPrefix initiates zero builds (checked synchronously
			// via buildSeq), zero surveys, and zero observed mutations.
			buildSeqBefore := m.buildSeq.Load()
			coldKnown, err := eng.BuildKnownPrefix(t.Context(), sess, []api.Message{intent}, frame)
			testutil.FailErr(t, "cold BuildKnownPrefix", err)
			if got := m.buildSeq.Load(); got != buildSeqBefore {
				t.Fatalf("idle BuildKnownPrefix incremented buildSeq from %d to %d", buildSeqBefore, got)
			}
			if got := surveyCalls.Load(); got != 0 {
				t.Fatalf("idle BuildKnownPrefix initiated %d surveys, want 0", got)
			}
			if _, mutated := m.observed.Load(sess.ID); mutated {
				t.Fatal("idle BuildKnownPrefix mutated observed scopes")
			}

			// 2. Cold real turn schedules warming without blocking on or joining the held survey,
			// guarded by a harness watchdog so any join regression fails cleanly.
			eng.BeginPromptTurn(sess.ID)
			eng.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(frame.RunContext, sess, []api.Message{intent}).SurfaceID)
			type liveRes struct {
				msgs []api.Message
				err  error
			}
			liveDone := make(chan liveRes, 1)
			go func() {
				msgs, lerr := eng.BuildCompletionMessages(t.Context(), sess, []api.Message{intent}, &frame)
				liveDone <- liveRes{msgs: msgs, err: lerr}
			}()
			var coldLive []api.Message
			select {
			case r := <-liveDone:
				testutil.FailErr(t, "cold BuildCompletionMessages", r.err)
				coldLive = r.msgs
			case <-time.After(5 * time.Second):
				unblockSurvey()
				t.Fatal("cold BuildCompletionMessages blocked on held policy survey")
			}
			select {
			case <-surveyEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("cold real turn did not schedule background policy survey")
			}
			if len(coldKnown) == 0 || len(coldLive) < len(coldKnown) {
				t.Fatalf("unexpected cold lengths: known=%d live=%d", len(coldKnown), len(coldLive))
			}
			for i := range coldKnown {
				if coldKnown[i].Role != coldLive[i].Role || coldKnown[i].Content != coldLive[i].Content || coldKnown[i].PromptCacheBreakpoint != coldLive[i].PromptCacheBreakpoint {
					t.Fatalf("cold parity diverged at %d (breakpoint known=%q live=%q)", i, coldKnown[i].PromptCacheBreakpoint, coldLive[i].PromptCacheBreakpoint)
				}
			}

			// 3. Within-assembly coherence: join the detached build via Warm after
			// unblocking (keeping the released lister), then publish via Warm after
			// Index returns cold but before assembly calls ProjectRoot/ResolveCurrent.
			unblockSurvey()
			m.Warm(t.Context(), sess)
			midPublishIndex := func(ctx context.Context, s *api.Session) (api.Message, bool) {
				msg, ok := m.Index(ctx, s)
				if !ok {
					m.Warm(context.Background(), s)
				}
				return msg, ok
			}

			// 3a. Cold idle projection with mid-assembly publication excludes overlay from prefix.
			m.Forget(sess.ID)
			engMidIdle := prefixAssemblyEngineWithIndex(t, m, midPublishIndex)
			midIdleMsgs, err := engMidIdle.BuildKnownPrefix(t.Context(), sess, []api.Message{intent}, frame)
			testutil.FailErr(t, "mid-publish cold BuildKnownPrefix", err)
			assertOverlayPlacement(t, "mid-publish cold BuildKnownPrefix", midIdleMsgs, intentMarker, "absent_from_prefix")

			// 3b. Cold live assembly with mid-assembly publication delivers overlay in tail after history.
			m.Forget(sess.ID)
			engMidLive := prefixAssemblyEngineWithIndex(t, m, midPublishIndex)
			engMidLive.BeginPromptTurn(sess.ID)
			engMidLive.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(frame.RunContext, sess, []api.Message{intent}).SurfaceID)
			midLiveMsgs, err := engMidLive.BuildCompletionMessages(t.Context(), sess, []api.Message{intent}, &frame)
			testutil.FailErr(t, "mid-publish cold BuildCompletionMessages", err)
			assertOverlayPlacement(t, "mid-publish cold BuildCompletionMessages", midLiveMsgs, intentMarker, "tail_after_history")

			// 4. Subsequent independent warm requests see the published state:
			// overlay is promoted when !withNested, stays excluded from idle prefix
			// and delivered in live tail when withNested, with exact parity.
			warmKnown, err := eng.BuildKnownPrefix(t.Context(), sess, []api.Message{intent}, frame)
			testutil.FailErr(t, "warm BuildKnownPrefix", err)
			eng.BeginPromptTurn(sess.ID)
			eng.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(frame.RunContext, sess, []api.Message{intent}).SurfaceID)
			warmLive, err := eng.BuildCompletionMessages(t.Context(), sess, []api.Message{intent}, &frame)
			testutil.FailErr(t, "warm BuildCompletionMessages", err)
			if withNested {
				assertOverlayPlacement(t, "warm BuildKnownPrefix (nested)", warmKnown, intentMarker, "absent_from_prefix")
				assertOverlayPlacement(t, "warm BuildCompletionMessages (nested)", warmLive, intentMarker, "tail_after_history")
			} else {
				assertOverlayPlacement(t, "warm BuildKnownPrefix (no nested)", warmKnown, intentMarker, "pre_history")
				assertOverlayPlacement(t, "warm BuildCompletionMessages (no nested)", warmLive, intentMarker, "pre_history")
			}
			if len(warmKnown) == 0 || len(warmLive) < len(warmKnown) {
				t.Fatalf("unexpected warm prefix lengths: known=%d live=%d", len(warmKnown), len(warmLive))
			}
			for i := range warmKnown {
				if warmKnown[i].Role != warmLive[i].Role || warmKnown[i].Content != warmLive[i].Content || warmKnown[i].PromptCacheBreakpoint != warmLive[i].PromptCacheBreakpoint {
					t.Fatalf("warm parity diverged at %d (breakpoint known=%q live=%q)", i, warmKnown[i].PromptCacheBreakpoint, warmLive[i].PromptCacheBreakpoint)
				}
			}
		})
	}
}

func assertOverlayPlacement(t *testing.T, label string, msgs []api.Message, intentMarker, mode string) {
	t.Helper()
	_, wire := projectAnthropicWire(t, msgs)
	iOverlay := strings.Index(wire, "OVERLAY_POLICY_BASE")
	iIntent := strings.Index(wire, intentMarker)
	if iIntent < 0 {
		t.Fatalf("%s: missing user intent marker %q", label, intentMarker)
	}
	switch mode {
	case "pre_history":
		if !(0 <= iOverlay && iOverlay < iIntent) {
			t.Fatalf("%s: expected overlay before history (overlay=%d intent=%d)", label, iOverlay, iIntent)
		}
	case "tail_after_history":
		if !(iOverlay > iIntent) {
			t.Fatalf("%s: expected overlay delivered after history (overlay=%d intent=%d)", label, iOverlay, iIntent)
		}
	case "absent_from_prefix":
		if iOverlay >= 0 {
			t.Fatalf("%s: expected overlay excluded from idle prefix (overlay=%d intent=%d)", label, iOverlay, iIntent)
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}
}
