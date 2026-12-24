package promptloop

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type activityRecorder struct {
	mu      sync.Mutex
	events  []api.ActivityEvent
	next    int
	changed chan struct{}
}

func newActivityRecorder() *activityRecorder {
	return &activityRecorder{changed: make(chan struct{}, 1)}
}

func (r *activityRecorder) ObserveActivity(ev api.ActivityEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

// waitFor returns the first event after the previous match that satisfies
// pred. Every observed event stays recorded, so none is missed.
func (r *activityRecorder) waitFor(t *testing.T, desc string, pred func(api.ActivityEvent) bool) api.ActivityEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		r.mu.Lock()
		for i := r.next; i < len(r.events); i++ {
			if pred(r.events[i]) {
				r.next = i + 1
				ev := r.events[i]
				r.mu.Unlock()
				return ev
			}
		}
		r.next = len(r.events)
		r.mu.Unlock()
		select {
		case <-r.changed:
		case <-deadline:
			r.mu.Lock()
			got := append([]api.ActivityEvent(nil), r.events...)
			r.mu.Unlock()
			t.Fatalf("timed out waiting for %s; observed %+v", desc, got)
			return api.ActivityEvent{}
		}
	}
}

func newPreparationPromptLoop(
	pub *events.Publisher,
	modelDeps ModelDeps,
	buildMessages func(context.Context, *api.Session, []api.Message, *inject.CoordinatorTurnFrame) ([]api.Message, error),
	preparePolicy func(context.Context, *api.Session, []api.Message) (tools.AgentPolicyBinding, error),
) *PromptLoop {
	return NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			Tools: toolstest.NewRegistry(),
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: buildMessages,
			ContextSurfaceDeps: ContextSurfaceDeps{
				PrepareAgentPolicy: preparePolicy,
			},
		},
		Model: modelDeps,
		Projection: ProjectionDeps{
			Events:         pub,
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	})
}

func TestPreparationActivityStallsAndRecoversInTheSamePhase(t *testing.T) {
	clock := newPrepClock()
	rec := newActivityRecorder()
	pub := &events.Publisher{ActivityObserver: rec}

	enteredPolicy := make(chan context.Context, 1)
	releasePolicy := make(chan struct{})
	dispatched := make(chan struct{})
	releaseDispatch := make(chan struct{})

	provider := &prepScreenedProvider{
		onStream: func(context.Context) {
			close(dispatched)
			<-releaseDispatch
		},
	}
	llmSvc := buildScreenedPromptLoopService(t, provider, nil)

	loop := newPreparationPromptLoop(
		pub,
		ModelDeps{
			LLMService: llmSvc,
			PrepClock:  prepPhaseClock(clock),
		},
		func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
			return history, nil
		},
		func(ctx context.Context, _ *api.Session, _ []api.Message) (tools.AgentPolicyBinding, error) {
			childCtx, span := observability.BeginBlockingPhase(ctx, observability.PhasePolicyBinding,
				observability.PhaseOwner{CallID: "owner-policy", Role: observability.CallRoleCoordinator}, nil)
			defer span.End(nil)
			enteredPolicy <- childCtx
			select {
			case <-releasePolicy:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	)

	sess := &api.Session{ID: "sess-prep", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(t.Context(), PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-prep", AttemptID: "attempt-prep",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "hello"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		done <- err
	}()

	// 1. Initial preparing_context lease carries turn/attempt/call/role and turn_preparation.
	opened := rec.waitFor(t, "initial preparing_context lease", func(ev api.ActivityEvent) bool {
		return ev.Kind == api.ActivityKindPreparingContext && ev.Status == api.ActivityStatusActive && ev.LocalPhase == api.ActivityLocalPhaseTurnPreparation
	})
	if opened.TurnID != "turn-prep" || opened.AttemptID != "attempt-prep" || opened.CallID == "" || opened.Role != api.ActivityCallRoleCoordinator || opened.Stalled {
		t.Fatalf("unexpected opened lease: %+v", opened)
	}

	// 2. Entering policy_binding projects the active required child phase immediately.
	policyCtx := <-enteredPolicy
	rec.waitFor(t, "active policy_binding phase", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Status == api.ActivityStatusActive && !ev.Stalled && ev.LocalPhase == api.ActivityLocalPhasePolicyBinding
	})

	// 3. Advance 30s without progress -> stalled=true in policy_binding.
	clock.Advance(observability.PrepStallThreshold)
	stalledEv := rec.waitFor(t, "stalled policy_binding lease", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Status == api.ActivityStatusActive && ev.Stalled && ev.LocalPhase == api.ActivityLocalPhasePolicyBinding
	})
	if stalledEv.TurnID != "turn-prep" || stalledEv.AttemptID != "attempt-prep" {
		t.Fatalf("stalled lease lost correlation: %+v", stalledEv)
	}

	// 4. Work resumes in the SAME phase -> clears stalled=false on the open lease.
	observability.RecordPhaseWork(policyCtx, 1)
	rec.waitFor(t, "same-phase stall recovery", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Status == api.ActivityStatusActive && !ev.Stalled && ev.LocalPhase == api.ActivityLocalPhasePolicyBinding
	})

	// 5. Unblock policy -> enters outbound_gate before provider dispatch.
	close(releasePolicy)
	rec.waitFor(t, "outbound_gate transition", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Status == api.ActivityStatusActive && !ev.Stalled && ev.LocalPhase == api.ActivityLocalPhaseOutboundGate
	})

	// 6. Provider dispatch closes preparing_context cleanly.
	<-dispatched
	rec.waitFor(t, "preparing_context done on dispatch", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Status == api.ActivityStatusDone
	})
	if active := pub.SessionActivities(sess.ID); len(active) != 0 {
		t.Fatalf("preparing lease leaked after dispatch: %+v", active)
	}

	close(releaseDispatch)
	if err := <-done; err != nil {
		t.Fatalf("PromptLoop.Run failed: %v", err)
	}
}

func TestCumulativeCredentialWorkClearsStallWithoutLateRestall(t *testing.T) {
	clock := newPrepClock()
	rec := newActivityRecorder()
	pub := &events.Publisher{ActivityObserver: rec}

	enteredCred := make(chan context.Context, 1)
	releaseCred := make(chan struct{})

	provider := &prepScreenedProvider{}
	llmSvc := buildScreenedPromptLoopService(t, provider, nil)

	loop := newPreparationPromptLoop(
		pub,
		ModelDeps{
			LLMService: llmSvc,
			PrepClock:  prepPhaseClock(clock),
		},
		func(ctx context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
			childCtx, span := observability.BeginBlockingPhase(ctx, observability.PhaseCredentialWait,
				observability.PhaseOwner{JoinedJob: "credential:proj-1:r1:1:1"}, nil)
			defer span.End(nil)
			// A detached context carries no foreground monitor.
			detached := observability.WithoutPrepProgressMonitor(childCtx)
			if observability.PrepProgressMonitorFromContext(detached) != nil {
				t.Error("WithoutPrepProgressMonitor did not detach monitor")
			}
			enteredCred <- childCtx
			select {
			case <-releaseCred:
				return history, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		nil,
	)

	sess := &api.Session{ID: "sess-prep-cum", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(t.Context(), PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-cum", AttemptID: "attempt-cum",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "hello"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		done <- err
	}()

	opened := rec.waitFor(t, "opened lease", func(ev api.ActivityEvent) bool {
		return ev.Kind == api.ActivityKindPreparingContext && ev.Status == api.ActivityStatusActive
	})
	credCtx := <-enteredCred
	rec.waitFor(t, "active credential_wait phase", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && !ev.Stalled && ev.LocalPhase == api.ActivityLocalPhaseCredentialWait
	})

	// Stall after 30s without progress in credential_wait.
	clock.Advance(observability.PrepStallThreshold)
	rec.waitFor(t, "stalled credential_wait", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Stalled && ev.LocalPhase == api.ActivityLocalPhaseCredentialWait
	})

	// Accepted cumulative progress in the SAME credential_wait phase must clear stalled=false.
	mon := observability.PrepProgressMonitorFromContext(credCtx)
	if mon == nil || !mon.RecordCumulativeWork("credential:proj-1:r1:1:1", 4) {
		t.Fatal("expected RecordCumulativeWork to accept advancing cumulative count")
	}
	rec.waitFor(t, "cumulative work cleared stalled in same phase", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && !ev.Stalled && ev.LocalPhase == api.ActivityLocalPhaseCredentialWait
	})

	// Non-advancing cumulative count must be ignored and not re-stall.
	if mon.RecordCumulativeWork("credential:proj-1:r1:1:1", 4) {
		t.Fatal("duplicate cumulative count should be ignored")
	}

	// Verify live snapshot stays un-stalled (no late re-stall from previous sequence).
	snap := pub.SessionActivities(sess.ID)
	if len(snap) != 1 || snap[0].Stalled || snap[0].LocalPhase != api.ActivityLocalPhaseCredentialWait {
		t.Fatalf("expected un-stalled credential_wait snapshot after cumulative recovery, got %+v", snap)
	}

	close(releaseCred)
	if err := <-done; err != nil {
		t.Fatalf("PromptLoop.Run failed: %v", err)
	}
	if active := pub.SessionActivities(sess.ID); len(active) != 0 {
		t.Fatalf("preparing lease leaked after completion: %+v", active)
	}
}

func TestActivityLeaseRejectsDelayedSupersededMonitorUpdates(t *testing.T) {
	var published []api.ActivityEvent
	lease := &activityLease{
		event: api.ActivityEvent{
			ActivityID: "lease-1",
			SessionID:  "sess-1",
			Kind:       api.ActivityKindPreparingContext,
			Status:     api.ActivityStatusActive,
			LocalPhase: api.ActivityLocalPhaseTurnPreparation,
		},
		publish: func(ev api.ActivityEvent) {
			published = append(published, ev)
		},
	}

	// Monitor 1 enters policy_binding (seq 1), stalls (seq 2), recovers (seq 3).
	lease.advanceMonitor(1, api.ActivityLocalPhaseTurnPreparation)
	lease.reportLocalPhase(1, 1, api.ActivityLocalPhasePolicyBinding, false)
	lease.reportLocalPhase(1, 2, api.ActivityLocalPhasePolicyBinding, true)
	lease.reportLocalPhase(1, 3, api.ActivityLocalPhasePolicyBinding, false)

	// Delayed callback from monitor 1 seq 2 must NOT restore stalled=true.
	lease.reportLocalPhase(1, 2, api.ActivityLocalPhasePolicyBinding, true)
	if lease.event.Stalled {
		t.Fatal("delayed earlier stateSeq restored stalled flag after same-phase recovery")
	}

	// Advance to monitor 2 (outbound_gate).
	lease.advanceMonitor(2, api.ActivityLocalPhaseOutboundGate)
	// Delayed callback from monitor 1 (even higher seq 99) must NOT overwrite monitor 2.
	lease.reportLocalPhase(1, 99, api.ActivityLocalPhasePolicyBinding, true)
	if lease.event.LocalPhase != api.ActivityLocalPhaseOutboundGate || lease.event.Stalled {
		t.Fatalf("delayed old monitor overwrote outbound_gate: %+v", lease.event)
	}

	// Terminal finish rejects any subsequent update.
	lease.finish()
	countBefore := len(published)
	lease.reportLocalPhase(2, 5, api.ActivityLocalPhaseCredentialWait, true)
	if len(published) != countBefore {
		t.Fatal("closed lease published after finish")
	}
}

type noCallClient struct {
	t *testing.T
}

func (c *noCallClient) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	c.t.Error("provider Complete must not be called after 90s local prep stall cancellation")
	return nil, errors.New("unexpected provider call")
}

func (c *noCallClient) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.t.Error("provider Stream must not be called after 90s local prep stall cancellation")
	return nil, errors.New("unexpected provider call")
}

func TestNoProgressCancelClosesLeaseWithoutDispatch(t *testing.T) {
	clock := newPrepClock()
	rec := newActivityRecorder()
	pub := &events.Publisher{ActivityObserver: rec}

	entered := make(chan struct{})
	loop := newPreparationPromptLoop(
		pub,
		ModelDeps{
			LLM:       &noCallClient{t: t},
			PrepClock: prepPhaseClock(clock),
		},
		func(ctx context.Context, _ *api.Session, _ []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
			_, span := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryRead, observability.PhaseOwner{}, nil)
			defer span.End(nil)
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		},
		nil,
	)

	sess := &api.Session{ID: "sess-prep-cancel", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
	errCh := make(chan error, 1)
	go func() {
		_, err := loop.Run(t.Context(), PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-cancel", AttemptID: "attempt-cancel",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "hello"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		errCh <- err
	}()

	opened := rec.waitFor(t, "opened lease", func(ev api.ActivityEvent) bool {
		return ev.Kind == api.ActivityKindPreparingContext && ev.Status == api.ActivityStatusActive
	})
	<-entered
	clock.Advance(observability.PrepStallThreshold)
	rec.waitFor(t, "stalled history_read", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Stalled && ev.LocalPhase == api.ActivityLocalPhaseHistoryRead
	})

	clock.AwaitTimers(t, observability.PrepNoProgressCancelTimeout-observability.PrepStallThreshold, 1)
	clock.Advance(observability.PrepNoProgressCancelTimeout - observability.PrepStallThreshold)
	err := <-errCh
	if stalled, ok := errors.AsType[*observability.LocalPreparationStalledError](err); !ok || stalled == nil {
		t.Fatalf("expected LocalPreparationStalledError, got %v", err)
	}
	rec.waitFor(t, "closed lease after 90s cancel", func(ev api.ActivityEvent) bool {
		return ev.ActivityID == opened.ActivityID && ev.Status == api.ActivityStatusDone
	})
	if active := pub.SessionActivities(sess.ID); len(active) != 0 {
		t.Fatalf("preparing lease leaked after stall cancel: %+v", active)
	}
}
