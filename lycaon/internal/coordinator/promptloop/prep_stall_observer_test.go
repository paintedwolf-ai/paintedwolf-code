package promptloop

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/policytest"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type prepTestTimer struct {
	deadline time.Time
	ch       chan time.Time
	fired    bool
}

type prepTestClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*prepTestTimer
	armed  chan struct{}
}

func newPrepTestClock(start time.Time) *prepTestClock {
	return &prepTestClock{now: start, armed: make(chan struct{}, 64)}
}

func (c *prepTestClock) PhaseClock() observability.PhaseClock {
	return observability.PhaseClock{
		Now: func() time.Time {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.now
		},
		After: func(d time.Duration) <-chan time.Time {
			c.mu.Lock()
			tm := &prepTestTimer{deadline: c.now.Add(d), ch: make(chan time.Time, 1)}
			if d <= 0 {
				tm.fired = true
				tm.ch <- c.now
			} else {
				c.timers = append(c.timers, tm)
			}
			c.mu.Unlock()
			select {
			case c.armed <- struct{}{}:
			default:
			}
			return tm.ch
		},
	}
}

func (c *prepTestClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	for _, tm := range c.timers {
		if !tm.fired && !tm.deadline.After(now) {
			tm.fired = true
			tm.ch <- now
		}
	}
	c.mu.Unlock()
}

type prepDirectStreamClient struct {
	onDispatch func(ctx context.Context)
	dispatches atomic.Int64
}

func (c *prepDirectStreamClient) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "ok", ProviderID: "test", Model: "test-model", FinishReason: "end_turn"}, nil
}

func (c *prepDirectStreamClient) Stream(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.dispatches.Add(1)
	if c.onDispatch != nil {
		c.onDispatch(ctx)
	}
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{Content: "ok", ProviderID: "test", Model: "test-model"}
	ch <- modelcall.StreamChunk{Done: true, FinishReason: "end_turn", ProviderID: "test", Model: "test-model"}
	close(ch)
	return ch, nil
}

type prepScreenedProvider struct {
	onStream   func(ctx context.Context)
	dispatches atomic.Int64
}

func (p *prepScreenedProvider) ID() string                       { return "test-screened" }
func (p *prepScreenedProvider) Name() string                     { return "Test Screened" }
func (p *prepScreenedProvider) Profile() providerprofile.Profile { return providerprofile.Default() }
func (p *prepScreenedProvider) Models() []modelinfo.Entry {
	return []modelinfo.Entry{{ID: "test-model", ContextLength: 200000, MaxTokens: 4096}}
}
func (p *prepScreenedProvider) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	p.dispatches.Add(1)
	return &modelcall.Completion{Content: "ok", ProviderID: p.ID(), Model: "test-model", FinishReason: "end_turn"}, nil
}
func (p *prepScreenedProvider) Stream(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	p.dispatches.Add(1)
	if p.onStream != nil {
		p.onStream(ctx)
	}
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- modelcall.StreamChunk{Content: "ok", ProviderID: p.ID(), Model: "test-model"}
	ch <- modelcall.StreamChunk{Done: true, FinishReason: "end_turn", ProviderID: p.ID(), Model: "test-model"}
	close(ch)
	return ch, nil
}

func buildScreenedPromptLoopService(
	t *testing.T,
	provider *prepScreenedProvider,
	evidenceFn func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, error),
) *llm.Service {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "0")
	t.Setenv("LYCAON_LLM_MANUAL", "0")
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	screen := llm.NewModelSecretScreen(matcher, nil)
	screen.SetManagedSecretEvidence(evidenceFn)
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.json"))
	testutil.FailErr(t, "open provider catalog", err)
	reg, err := llm.NewRegistry(t.Context(), catalog, nil, nil)
	testutil.FailErr(t, "build provider registry", err)
	reg.SetOutboundSecretScreen(screen)
	testutil.FailErr(t, "register screened provider", reg.Register(provider))
	policy := policytest.New(t, llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: provider.ID(), Model: "test-model"},
	})
	return &llm.Service{
		Registry: reg,
		Router:   llm.NewStaticModelRouter(policy),
	}
}

func TestPrepStallObserverBothPhasesPreserveObserverCancelAndRejectStaleCallbacks(t *testing.T) {
	for _, phaseKind := range []string{"assembly", "outbound_gate"} {
		t.Run(phaseKind+"_observer_only_and_cancel_prevents_transport", func(t *testing.T) {
			clock := newPrepTestClock(time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC))
			entered := make(chan struct{})
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()

			sess := &api.Session{ID: "sess-obs-" + phaseKind, ProjectID: "proj-1", Posture: api.SessionPostureBuild}
			ownerCh := make(chan observability.PrepStallSnapshot, 2)
			ctxObserverCh := make(chan observability.PrepStallSnapshot, 2)

			directClient := &prepDirectStreamClient{}
			screenedProvider := &prepScreenedProvider{}
			modelDeps := ModelDeps{
				PrepClock:   clock.PhaseClock(),
				OnPrepStall: func(snap observability.PrepStallSnapshot) { ownerCh <- snap },
			}
			if phaseKind == "assembly" {
				// Keep direct LLM injection covered for assembly stalls.
				modelDeps.LLM = directClient
			} else {
				// Exercise the real sessionRoutingClient LLMService registry/router screened path.
				modelDeps.LLMService = buildScreenedPromptLoopService(t, screenedProvider, func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
					_, span := observability.BeginBlockingPhase(ctx, "outbound_required_wait", nil,
						"owner_job_seq", uint64(9), "owner_call_id", "owner-9", "joined_job_id", "gate-job-9")
					defer span.End(nil)
					close(entered)
					// Even if screening ignores ctx.Done and returns nil after cancel, transport must not run.
					<-release
					return nil, nil
				})
			}

			deps := PromptLoopDeps{
				Context: ContextDeps{
					Tools:  toolstest.NewRegistry(),
					Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
					ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
						return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
					},
					BuildMessages: func(ctx context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						if phaseKind == "assembly" {
							_, span := observability.BeginBlockingPhase(ctx, "assembly_required_wait", nil,
								"owner_job_seq", uint64(5), "owner_call_id", "owner-5", "joined_job_id", "asm-job-5")
							defer span.End(nil)
							close(entered)
							<-release
						}
						return h, nil
					},
				},
				Model: modelDeps,
				Projection: ProjectionDeps{
					AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
					UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
				},
			}

			// Context carries ONLY WithPrepStallObserver (no pre-existing monitor).
			runCtx := observability.WithPrepStallObserver(t.Context(), func(snap observability.PrepStallSnapshot) {
				ctxObserverCh <- snap
			})

			done := make(chan error, 1)
			go func() {
				_, err := NewPromptLoop(deps).Run(runCtx, PromptRunInput{
					SessionID: sess.ID, Session: sess, TurnID: "turn-" + phaseKind, AttemptID: "att-1",
					History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "test stall"}},
					ProfileID: "explore_readonly",
					ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
				})
				done <- err
			}()

			testutil.AwaitClosed(t, phaseKind+" entered", entered)
			clock.advance(30 * time.Second)
			var ctxSnap, ownerSnap observability.PrepStallSnapshot
			select {
			case ctxSnap = <-ctxObserverCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: context-only observer was lost", phaseKind)
			}
			select {
			case ownerSnap = <-ownerCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: attempt owner observer did not receive stall snapshot", phaseKind)
			}
			if ctxSnap.Cancel == nil || ownerSnap.Cancel == nil {
				t.Fatalf("%s: stall snapshot missing usable Cancel", phaseKind)
			}

			// Cancel during stall, then release dependency returning nil -> zero transport writes.
			ownerSnap.Cancel()
			releaseOnce()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("%s: canceled stall unexpectedly succeeded", phaseKind)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: turn did not exit after cancel", phaseKind)
			}
			if got := directClient.dispatches.Load() + screenedProvider.dispatches.Load(); got != 0 {
				t.Fatalf("%s: late transport occurred after stall cancel: %d dispatches", phaseKind, got)
			}
		})
	}

	t.Run("delayed_cancel_after_progress_and_dispatch_is_noop", func(t *testing.T) {
		clock := newPrepTestClock(time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC))
		entered := make(chan struct{})
		proceedProgress := make(chan struct{})
		progressRecorded := make(chan struct{})
		proceedDispatch := make(chan struct{})
		dispatched := make(chan struct{})
		closeProgress := sync.OnceFunc(func() { close(proceedProgress) })
		closeDispatch := sync.OnceFunc(func() { close(proceedDispatch) })
		defer closeProgress()
		defer closeDispatch()

		client := &prepDirectStreamClient{
			onDispatch: func(context.Context) {
				close(dispatched)
			},
		}
		sess := &api.Session{ID: "sess-stale-cb", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
		stalledCh := make(chan observability.PrepStallSnapshot, 2)

		deps := PromptLoopDeps{
			Context: ContextDeps{
				Tools:  toolstest.NewRegistry(),
				Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
					return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
				},
				BuildMessages: func(ctx context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					childCtx, span := observability.BeginBlockingPhase(ctx, "progressing_work", nil,
						"owner_job_seq", uint64(11), "joined_job_id", "prog-job-11")
					defer span.End(nil)
					close(entered)
					<-proceedProgress
					observability.RecordPrepWorkUnit(childCtx, "prog-job-11", 1)
					close(progressRecorded)
					<-proceedDispatch
					return h, nil
				},
			},
			Model: ModelDeps{
				LLM:         client,
				PrepClock:   clock.PhaseClock(),
				OnPrepStall: func(snap observability.PrepStallSnapshot) { stalledCh <- snap },
			},
			Projection: ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
			},
		}

		done := make(chan error, 1)
		go func() {
			_, err := NewPromptLoop(deps).Run(t.Context(), PromptRunInput{
				SessionID: sess.ID, Session: sess, TurnID: "turn-stale", AttemptID: "att-1",
				History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "progress after stall"}},
				ProfileID: "explore_readonly",
				ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
			})
			done <- err
		}()

		testutil.AwaitClosed(t, "progressing_work entered", entered)
		clock.advance(30 * time.Second)
		var snap observability.PrepStallSnapshot
		select {
		case snap = <-stalledCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected stall at 30s")
		}

		// Make forward progress via RecordPrepWorkUnit, then invoke delayed stale snap.Cancel().
		closeProgress()
		testutil.AwaitClosed(t, "progress recorded", progressRecorded)
		snap.Cancel()

		// Release dispatch and verify turn succeeds with 1 transport write (no stale cancel!).
		closeDispatch()
		testutil.AwaitClosed(t, "dispatched after progress", dispatched)
		snap.Cancel()

		select {
		case err := <-done:
			testutil.FailErr(t, "turn after progress and stale cancel", err)
		case <-time.After(3 * time.Second):
			t.Fatal("turn did not finish")
		}
		if got := client.dispatches.Load(); got != 1 {
			t.Fatalf("dispatches = %d, want 1", got)
		}
	})

	t.Run("dispatch_interleaving_stale_cancel_and_watchdog_stopped_for_live_stream", func(t *testing.T) {
		clock := newPrepTestClock(time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC))
		gateEntered := make(chan struct{})
		proceedGate := make(chan struct{})
		streamChunkReady := make(chan struct{})
		streamProceed := make(chan struct{})
		closeGate := sync.OnceFunc(func() { close(proceedGate) })
		closeStream := sync.OnceFunc(func() { close(streamProceed) })
		defer closeGate()
		defer closeStream()

		provider := &prepScreenedProvider{
			onStream: func(ctx context.Context) {
				close(streamChunkReady)
				<-streamProceed
				if ctx.Err() != nil {
					t.Errorf("live provider stream context canceled after dispatch: %v", context.Cause(ctx))
				}
			},
		}
		svc := buildScreenedPromptLoopService(t, provider, func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
			_, span := observability.BeginBlockingPhase(ctx, "outbound_gate_race", nil,
				"owner_job_seq", uint64(19), "joined_job_id", "gate-race-19")
			defer span.End(nil)
			close(gateEntered)
			<-proceedGate
			return nil, nil
		})

		sess := &api.Session{ID: "sess-dispatch-race", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
		stalledCh := make(chan observability.PrepStallSnapshot, 4)
		deps := PromptLoopDeps{
			Context: ContextDeps{
				Tools:  toolstest.NewRegistry(),
				Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
					return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
				},
				BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return h, nil
				},
			},
			Model: ModelDeps{
				LLMService:  svc,
				PrepClock:   clock.PhaseClock(),
				OnPrepStall: func(snap observability.PrepStallSnapshot) { stalledCh <- snap },
			},
			Projection: ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
			},
		}

		done := make(chan error, 1)
		go func() {
			_, err := NewPromptLoop(deps).Run(t.Context(), PromptRunInput{
				SessionID: sess.ID, Session: sess, TurnID: "turn-dispatch-race", AttemptID: "att-1",
				History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "dispatch race"}},
				ProfileID: "explore_readonly",
				ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
			})
			done <- err
		}()

		testutil.AwaitClosed(t, "outbound gate entered", gateEntered)
		clock.advance(30 * time.Second)
		var snap observability.PrepStallSnapshot
		select {
		case snap = <-stalledCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected outbound gate stall at 30s")
		}

		// Release screening so real screened dispatch notifies observer -> gateMon.Stop() runs,
		// then fire concurrent stale Cancel()s AND advance the prep clock by 120s while the
		// provider stream is live: neither may trip the preparation watchdog or cancel the stream.
		closeGate()
		testutil.AwaitClosed(t, "provider stream dispatched", streamChunkReady)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				snap.Cancel()
			}()
		}
		wg.Wait()
		clock.advance(120 * time.Second)
		closeStream()

		select {
		case err := <-done:
			testutil.FailErr(t, "already-dispatched provider stream must survive stale cancel and 120s clock advance", err)
		case <-time.After(3 * time.Second):
			t.Fatal("turn did not complete")
		}
		if got := provider.dispatches.Load(); got != 1 {
			t.Fatalf("dispatches = %d, want 1", got)
		}
	})
}
