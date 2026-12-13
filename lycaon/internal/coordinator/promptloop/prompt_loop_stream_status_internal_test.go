package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompleteStreamPublishesLLMErrorWhenTheCallFails(t *testing.T) {
	projectID := eventFixtureProject(t)
	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	gated := newGatedFailingStreamLLM(errors.New("provider hung up"))
	loop := NewPromptLoop(PromptLoopDeps{
		Model: ModelDeps{
			LLM:              gated,
			CompactionConfig: staticCompactionConfig,
		},
		Projection: ProjectionDeps{
			Events: pub,
		},
		Context: ContextDeps{
			Policy: &recordingToolPolicy{},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})
	sess := &api.Session{ID: "s1", ProjectID: projectID, WorkspacePath: t.TempDir()}
	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, unsub, err := hub.Subscribe(subCtx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, streamErr := loop.Model.completeStream(context.Background(), sess, "s1", []api.Message{{Role: api.MessageRoleUser, Content: "go"}}, "coordinator", 0, 8, false, nil, nil)
		if streamErr == nil {
			t.Error("completeStream returned nil error for a failing stream")
		}
	}()

	<-gated.started
	hub.FlushDebounced()
	activeEvents := drainTopic(t, ch)
	if len(activeEvents) != 1 {
		t.Fatalf("published %d llm events before the stream failed, want 1 active", len(activeEvents))
	}
	var active api.LLMCallEvent
	if err := json.Unmarshal(activeEvents[0].Data, &active); err != nil {
		testutil.FailErr(t, "unmarshal active llm event", err)
	}
	if active.Status != api.LLMCallStatusActive {
		t.Fatalf("pre-failure status = %q want active", active.Status)
	}

	close(gated.release)
	<-done
	hub.FlushDebounced()
	terminalEvents := drainTopic(t, ch)
	if len(terminalEvents) != 1 {
		t.Fatalf("published %d llm events after the stream failed, want 1 error", len(terminalEvents))
	}
	var terminal api.LLMCallEvent
	if err := json.Unmarshal(terminalEvents[0].Data, &terminal); err != nil {
		testutil.FailErr(t, "unmarshal terminal llm event", err)
	}
	if terminal.Status != api.LLMCallStatusError {
		t.Fatalf("terminal status = %q want error", terminal.Status)
	}
	// Both events identify the same call.
	if terminal.CallID != active.CallID || terminal.CallID == "" {
		t.Fatalf("terminal call_id = %q want the active call_id %q", terminal.CallID, active.CallID)
	}
}

func TestCompleteStreamPublishesLLMActiveBeforeUserTurnCompletes(t *testing.T) {
	projectID := eventFixtureProject(t)
	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	gated := newGatedUsageStreamLLM(modelcall.TokenUsage{PromptTokens: 1, CompletionTokens: 1})
	loop := NewPromptLoop(PromptLoopDeps{
		Model: ModelDeps{
			LLM:              gated,
			CompactionConfig: staticCompactionConfig,
		},
		Projection: ProjectionDeps{
			Events: pub,
		},
		Context: ContextDeps{
			Policy: &recordingToolPolicy{},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})
	sess := &api.Session{ID: "s1", ProjectID: projectID, WorkspacePath: t.TempDir()}
	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, unsub, err := hub.Subscribe(subCtx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, err := loop.Model.completeStream(context.Background(), sess, "s1", []api.Message{{Role: api.MessageRoleUser, Content: "go"}}, "coordinator", 0, 8, false, nil, nil)
		testutil.FailErr(t, "completeStream failed", err)
	}()

	// Stream entry confirms the active event was published.
	<-gated.started
	hub.FlushDebounced()
	active := drainTopic(t, ch)
	if len(active) != 1 {
		t.Fatalf("published %d llm events before stream completed, want 1 active", len(active))
	}
	var ev api.LLMCallEvent
	if err := json.Unmarshal(active[0].Data, &ev); err != nil {
		testutil.FailErr(t, "unmarshal active llm event", err)
	}
	if ev.Status != api.LLMCallStatusActive {
		t.Fatalf("pre-completion status = %q want active", ev.Status)
	}
	if ev.CoordinatorLoop == nil || !ev.CoordinatorLoop.Guarded {
		t.Fatalf("user turn coordinator_loop = %+v want guarded", ev.CoordinatorLoop)
	}
	if ev.CoordinatorLoop.HostTurn {
		t.Fatalf("user turn host_turn = true want false")
	}

	close(gated.release)
	<-done
	hub.FlushDebounced()
	finished := drainTopic(t, ch)
	if len(finished) != 1 {
		t.Fatalf("published %d llm events after stream completed, want 1 ok", len(finished))
	}
	if err := json.Unmarshal(finished[0].Data, &ev); err != nil {
		testutil.FailErr(t, "unmarshal ok llm event", err)
	}
	if ev.Status != api.LLMCallStatusOK {
		t.Fatalf("post-completion status = %q want ok", ev.Status)
	}
}

func TestCompleteStreamPublishesLLMForCoordinatorTurns(t *testing.T) {
	projectID := eventFixtureProject(t)
	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}})
	loop := NewPromptLoop(PromptLoopDeps{
		Model: ModelDeps{
			LLM:              client,
			CompactionConfig: staticCompactionConfig,
		},
		Projection: ProjectionDeps{
			Events: pub,
		},
		Context: ContextDeps{
			Policy: &recordingToolPolicy{},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})
	sess := &api.Session{ID: "s1", ProjectID: projectID, WorkspacePath: t.TempDir()}
	worker := &api.Session{ID: "w1", ProjectID: projectID, WorkspacePath: t.TempDir(), ParentSessionID: "s1"}
	history := []api.Message{{Role: api.MessageRoleUser, Content: "go"}}

	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, unsub, err := hub.Subscribe(subCtx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	// Worker turns do not publish session LLM events.
	if _, _, err := loop.Model.completeStream(context.Background(), worker, "w1", history, "implementer", 0, 8, false, nil, nil); err != nil {
		testutil.FailErr(t, "worker completeStream failed", err)
	}
	hub.FlushDebounced()
	drainLLM := drainTopic(t, ch)
	if len(drainLLM) != 0 {
		t.Fatalf("worker turn published %d llm events, want 0", len(drainLLM))
	}

	// Coordinator turns publish usage and loop progress.
	if _, _, err := loop.Model.completeStream(context.Background(), sess, "s1", history, "coordinator", 0, 8, false, nil, nil); err != nil {
		testutil.FailErr(t, "non-host coordinator completeStream failed", err)
	}
	hub.FlushDebounced()
	plain := drainTopic(t, ch)
	if len(plain) != 1 {
		t.Fatalf("non-host coordinator turn published %d llm events, want 1", len(plain))
	}
	var plainEv api.LLMCallEvent
	if err := json.Unmarshal(plain[0].Data, &plainEv); err != nil {
		testutil.FailErr(t, "unmarshal non-host llm event", err)
	}
	if plainEv.Status != api.LLMCallStatusOK {
		t.Fatalf("non-host status = %q want ok", plainEv.Status)
	}
	if plainEv.CoordinatorLoop == nil || !plainEv.CoordinatorLoop.Guarded {
		t.Fatalf("non-host coordinator_loop = %+v want guarded", plainEv.CoordinatorLoop)
	}
	if plainEv.CoordinatorLoop.HostTurn {
		t.Fatalf("non-host host_turn = true want false")
	}
	if plainEv.CoordinatorLoop.Iteration != 1 || plainEv.CoordinatorLoop.MaxIterations != 8 {
		t.Fatalf("non-host iteration = %d/%d want 1/8", plainEv.CoordinatorLoop.Iteration, plainEv.CoordinatorLoop.MaxIterations)
	}
	if plainEv.Tokens.ContextWindow != compaction.DefaultCompactionConfig().ModelContextWindow {
		t.Fatalf("context_window = %d want %d (model window for the ring)", plainEv.Tokens.ContextWindow, compaction.DefaultCompactionConfig().ModelContextWindow)
	}
	if plainEv.Tokens.CompactionThreshold <= 0 {
		t.Fatalf("compaction_threshold = %d want > 0", plainEv.Tokens.CompactionThreshold)
	}

	if _, _, err := loop.Model.completeStream(context.Background(), sess, "s1", history, "coordinator", 0, 8, true, nil, nil); err != nil {
		testutil.FailErr(t, "host first iteration completeStream failed", err)
	}
	hub.FlushDebounced()
	firstIter := drainTopic(t, ch)
	if len(firstIter) != 1 {
		t.Fatalf("host first iteration published %d llm events, want 1 (active+ok coalesce per session)", len(firstIter))
	}
	var firstEv api.LLMCallEvent
	if err := json.Unmarshal(firstIter[0].Data, &firstEv); err != nil {
		testutil.FailErr(t, "unmarshal first-iteration llm event", err)
	}
	if firstEv.Status != api.LLMCallStatusOK {
		t.Fatalf("first iteration status = %q want ok", firstEv.Status)
	}
	if firstEv.CoordinatorLoop == nil || firstEv.CoordinatorLoop.Iteration != 1 {
		t.Fatalf("first iteration coordinator_loop = %+v want iteration 1", firstEv.CoordinatorLoop)
	}

	if _, _, err := loop.Model.completeStream(context.Background(), sess, "s1", history, "coordinator", 1, 8, true, nil, nil); err != nil {
		testutil.FailErr(t, "host completeStream failed", err)
	}
	hub.FlushDebounced()
	hostLLM := drainTopic(t, ch)
	if len(hostLLM) != 1 {
		t.Fatalf("host turn published %d llm events, want 1 (active+ok coalesce per session)", len(hostLLM))
	}
	if hostLLM[0].Topic != api.EventTopicLLM {
		t.Fatalf("topic = %q want llm", hostLLM[0].Topic)
	}
	var ev api.LLMCallEvent
	if err := json.Unmarshal(hostLLM[0].Data, &ev); err != nil {
		testutil.FailErr(t, "unmarshal llm event", err)
	}
	if ev.Status != api.LLMCallStatusOK {
		t.Fatalf("status = %q want ok", ev.Status)
	}
	if ev.CoordinatorLoop == nil || !ev.CoordinatorLoop.HostTurn {
		t.Fatalf("llm event missing coordinator_loop: %+v", ev)
	}
	if !ev.CoordinatorLoop.Guarded {
		t.Fatalf("host coordinator_loop guarded = false want true")
	}
}

type recordingCostLedger struct {
	cost.CostTracker
	voided  []string
	unknown []string
}

func (r *recordingCostLedger) BeginCall(context.Context, cost.UsageEvent) error { return nil }
func (r *recordingCostLedger) VoidCall(_ context.Context, callID string) error {
	r.voided = append(r.voided, callID)
	return nil
}
func (r *recordingCostLedger) MarkCallUnknown(_ context.Context, callID string) error {
	r.unknown = append(r.unknown, callID)
	return nil
}

type scriptedStreamClient struct {
	fn func(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error)
}

func (c scriptedStreamClient) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, errors.New("unused")
}

func (c scriptedStreamClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return c.fn(ctx, req)
}

func TestCollectPromptStreamReceiptAccountingOnUncertainVsAnsweredFailure(t *testing.T) {
	sess := &api.Session{ID: "s1", ProjectID: "p1"}

	t.Run("definite answered 503 voids receipt", func(t *testing.T) {
		ledger := &recordingCostLedger{}
		turn := &modelTurn{Deps: ModelDeps{Cost: ledger}, Context: &promptContext{}}
		client := scriptedStreamClient{fn: func(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			providerretry.RequestDeliveryBudget(ctx, nil).ObserveAttemptOutcome(true, true)
			return nil, &failure.ProviderOverloadedError{ProviderID: "p", Model: "m", Status: 503}
		}}
		_, err := turn.collectPromptStream(t.Context(), sess, client, modelcall.CompletionRequest{}, nil, "call-503", "p", "m")
		if err == nil {
			t.Fatal("expected error")
		}
		if len(ledger.voided) != 1 || ledger.voided[0] != "call-503" || len(ledger.unknown) != 0 {
			t.Fatalf("voided=%v unknown=%v, want voided=[call-503] unknown=[]", ledger.voided, ledger.unknown)
		}
	})

	t.Run("written silent expiry marks receipt unknown", func(t *testing.T) {
		ledger := &recordingCostLedger{}
		turn := &modelTurn{Deps: ModelDeps{Cost: ledger}, Context: &promptContext{}}
		client := scriptedStreamClient{fn: func(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			providerretry.RequestDeliveryBudget(ctx, nil).ObserveAttemptOutcome(true, false)
			return nil, &failure.ProviderSilentError{ProviderID: "p", Model: "m", Attempts: 1, Writes: 1, UncertainDelivery: true}
		}}
		_, err := turn.collectPromptStream(t.Context(), sess, client, modelcall.CompletionRequest{}, nil, "call-silent", "p", "m")
		if err == nil {
			t.Fatal("expected error")
		}
		if len(ledger.unknown) != 1 || ledger.unknown[0] != "call-silent" || len(ledger.voided) != 0 {
			t.Fatalf("voided=%v unknown=%v, want voided=[] unknown=[call-silent]", ledger.voided, ledger.unknown)
		}
	})

	t.Run("cancellation after observed write preserves uncertainty even when cause replaces error", func(t *testing.T) {
		ledger := &recordingCostLedger{}
		turn := &modelTurn{Deps: ModelDeps{Cost: ledger}, Context: &promptContext{}}
		ctx, cancel := context.WithCancel(t.Context())
		client := scriptedStreamClient{fn: func(streamCtx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			providerretry.RequestDeliveryBudget(streamCtx, nil).ObserveAttemptOutcome(true, false)
			cancel()
			return nil, streamCtx.Err()
		}}
		_, err := turn.collectPromptStream(ctx, sess, client, modelcall.CompletionRequest{}, nil, "call-cancel-after-write", "p", "m")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(ledger.unknown) != 1 || ledger.unknown[0] != "call-cancel-after-write" || len(ledger.voided) != 0 {
			t.Fatalf("voided=%v unknown=%v, want voided=[] unknown=[call-cancel-after-write]", ledger.voided, ledger.unknown)
		}
	})
}

func TestClassifyTerminalLLMCause(t *testing.T) {
	unanswered := providerretry.RequestDeliveryBudget(providerretry.WithDeliveryBudget(t.Context()), nil)
	unanswered.ObserveAttemptOutcome(true, false)

	answered := providerretry.RequestDeliveryBudget(providerretry.WithDeliveryBudget(t.Context()), nil)
	answered.ObserveAttemptOutcome(true, true)

	if cause, unc := classifyTerminalLLMCause(context.Canceled, unanswered); cause != api.LLMCallTerminalCauseCanceled || !unc {
		t.Fatalf("canceled+unanswered = (%q, %v), want (canceled, true)", cause, unc)
	}
	if cause, unc := classifyTerminalLLMCause(&failure.ProviderSilentError{
		Writes: 1, UncertainDelivery: true, Cause: providerhttp.ErrResponseHeaderTimeout,
	}, unanswered); cause != api.LLMCallTerminalCauseResponseHeaderTimeout || !unc {
		t.Fatalf("header timeout = (%q, %v), want (response_header_timeout, true)", cause, unc)
	}
	if cause, unc := classifyTerminalLLMCause(&failure.ProviderOverloadedError{Status: 503}, answered); cause != api.LLMCallTerminalCauseCapacityExhausted || unc {
		t.Fatalf("overloaded = (%q, %v), want (capacity_exhausted, false)", cause, unc)
	}
	if cause, unc := classifyTerminalLLMCause(errors.New("boom"), unanswered); cause != api.LLMCallTerminalCauseUncertainDelivery || !unc {
		t.Fatalf("boom+unanswered = (%q, %v), want (uncertain_delivery, true)", cause, unc)
	}
	if cause, unc := classifyTerminalLLMCause(errors.New("boom"), answered); cause != api.LLMCallTerminalCauseProviderError || unc {
		t.Fatalf("boom+answered = (%q, %v), want (provider_error, false)", cause, unc)
	}
}

func TestPublishLLMCallErrorPrefersCanceledContext(t *testing.T) {
	cases := []struct {
		name          string
		answered      bool
		wantUncertain bool
	}{
		{name: "answered capacity stop", answered: true, wantUncertain: false},
		{name: "unanswered post-write stop preserves uncertainty", answered: false, wantUncertain: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectID := eventFixtureProject(t)
			hub := events.NewMemoryHub()
			pub := &events.Publisher{Hub: hub}
			loop := NewPromptLoop(PromptLoopDeps{
				Projection: ProjectionDeps{Events: pub},
			})
			sub, unsub, err := hub.Subscribe(t.Context(), events.Subscription{Project: projectID, Viewer: testutil.HostOwner()})
			testutil.FailErr(t, "hub.Subscribe failed", err)
			defer unsub()

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			budget := providerretry.RequestDeliveryBudget(providerretry.WithDeliveryBudget(t.Context()), nil)
			budget.ObserveAttemptOutcome(true, tc.answered)

			loop.Model.publishLLMCallError(
				ctx,
				&api.Session{ID: "sess-cancel", ProjectID: projectID},
				"sess-cancel",
				"call-cancel",
				"openai-1",
				"opaque-model-1",
				time.Now().UTC(),
				budget,
				errors.New("interrupted during wait"),
				nil,
			)
			hub.FlushDebounced()

			select {
			case ev := <-sub:
				var got api.LLMCallEvent
				if err := json.Unmarshal(ev.Payload, &got); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if got.TerminalCause != api.LLMCallTerminalCauseCanceled {
					t.Fatalf("terminal_cause = %q, want %q", got.TerminalCause, api.LLMCallTerminalCauseCanceled)
				}
				if got.UncertainDelivery != tc.wantUncertain {
					t.Fatalf("uncertain_delivery = %v, want %v", got.UncertainDelivery, tc.wantUncertain)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for canceled llm_call event")
			}
		})
	}
}
