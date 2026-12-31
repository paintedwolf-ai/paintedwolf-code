package promptloop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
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

func newPrepClock() *testutil.FakeClock {
	return testutil.NewFakeClock(time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC))
}

func prepPhaseClock(c *testutil.FakeClock) observability.PhaseClock {
	return observability.PhaseClock{Now: c.Now, After: c.After}
}

func prepLoopDeps(model ModelDeps, buildMessages func(context.Context, *api.Session, []api.Message, *inject.CoordinatorTurnFrame) ([]api.Message, error)) PromptLoopDeps {
	return PromptLoopDeps{
		Context: ContextDeps{
			Tools: toolstest.NewRegistry(),
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			BuildMessages: buildMessages,
		},
		Model: model,
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}
}

func runPrepTurn(t *testing.T, deps PromptLoopDeps, sessionID string) <-chan error {
	t.Helper()
	sess := &api.Session{ID: sessionID, ProjectID: "proj-1", Posture: api.SessionPostureBuild}
	done := make(chan error, 1)
	go func() {
		_, err := NewPromptLoop(deps).Run(t.Context(), PromptRunInput{
			SessionID: sess.ID, Session: sess, TurnID: "turn-" + sessionID, AttemptID: "att-1",
			History:   []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "prepare"}},
			ProfileID: "explore_readonly",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
		})
		done <- err
	}()
	return done
}

func awaitTurn(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not finish")
	}
	return nil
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
func (p *prepScreenedProvider) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: "test-model"}}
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
	matcher, err := secretmatch.BuildMatcher()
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

// A required dependency that ignores cancellation and returns after the
// no-progress deadline never reaches transport, in assembly or at the
// outbound gate.
func TestPrepNoProgressCancelPreventsLateTransport(t *testing.T) {
	for _, phase := range []string{"assembly", "outbound_gate"} {
		t.Run(phase, func(t *testing.T) {
			clock := newPrepClock()
			entered := make(chan struct{})
			canceled := make(chan struct{})
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			// The dependency sees the cancellation but returns only when released.
			hold := func(ctx context.Context, p observability.PrepPhase) {
				_, span := observability.BeginBlockingPhase(ctx, p, observability.PhaseOwner{JobSeq: 9, JoinedJob: "held-job"}, nil)
				defer span.End(nil)
				close(entered)
				<-ctx.Done()
				close(canceled)
				<-release
			}

			directClient := &prepDirectStreamClient{}
			screened := &prepScreenedProvider{}
			model := ModelDeps{PrepClock: prepPhaseClock(clock)}
			buildMessages := func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return h, nil
			}
			if phase == "assembly" {
				model.LLM = directClient
				buildMessages = func(ctx context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					hold(ctx, observability.PhaseAssemblyBoard)
					return h, nil
				}
			} else {
				model.LLMService = buildScreenedPromptLoopService(t, screened, func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
					hold(ctx, observability.PhaseEvidenceWait)
					return nil, nil
				})
			}
			done := runPrepTurn(t, prepLoopDeps(model, buildMessages), "sess-late-"+phase)

			testutil.AwaitClosed(t, phase+" dependency entered", entered)
			clock.Advance(observability.PrepStallThreshold)
			clock.AwaitTimers(t, observability.PrepNoProgressCancelTimeout-observability.PrepStallThreshold, 1)
			clock.Advance(observability.PrepNoProgressCancelTimeout - observability.PrepStallThreshold)
			testutil.AwaitClosed(t, phase+" dependency canceled", canceled)
			releaseOnce()
			err := awaitTurn(t, done)
			if stalled, ok := errors.AsType[*observability.LocalPreparationStalledError](err); !ok || stalled == nil || stalled.Owner.JobSeq != 9 {
				t.Fatalf("turn error = %v, want the local preparation stall", err)
			}
			if got := directClient.dispatches.Load() + screened.dispatches.Load(); got != 0 {
				t.Fatalf("transport ran after the no-progress cancel: %d dispatches", got)
			}
		})
	}
}

// Once transport is dispatched, the preparation deadline no longer applies.
func TestPrepMonitorStopsAtDispatch(t *testing.T) {
	clock := newPrepClock()
	gateEntered := make(chan struct{})
	proceedGate := make(chan struct{})
	streamReady := make(chan struct{})
	streamProceed := make(chan struct{})
	closeGate := sync.OnceFunc(func() { close(proceedGate) })
	closeStream := sync.OnceFunc(func() { close(streamProceed) })
	defer closeGate()
	defer closeStream()

	provider := &prepScreenedProvider{
		onStream: func(ctx context.Context) {
			close(streamReady)
			<-streamProceed
			if ctx.Err() != nil {
				t.Errorf("live provider stream canceled after dispatch: %v", context.Cause(ctx))
			}
		},
	}
	svc := buildScreenedPromptLoopService(t, provider, func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
		_, span := observability.BeginBlockingPhase(ctx, observability.PhaseEvidenceWait, observability.PhaseOwner{}, nil)
		defer span.End(nil)
		close(gateEntered)
		<-proceedGate
		return nil, nil
	})
	model := ModelDeps{LLMService: svc, PrepClock: prepPhaseClock(clock)}
	done := runPrepTurn(t, prepLoopDeps(model, func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		return h, nil
	}), "sess-dispatch")

	testutil.AwaitClosed(t, "outbound gate entered", gateEntered)
	clock.Advance(observability.PrepStallThreshold)
	closeGate()
	testutil.AwaitClosed(t, "provider stream dispatched", streamReady)
	clock.Advance(4 * observability.PrepNoProgressCancelTimeout)
	closeStream()
	testutil.FailErr(t, "dispatched turn", awaitTurn(t, done))
	if got := provider.dispatches.Load(); got != 1 {
		t.Fatalf("dispatches = %d, want 1", got)
	}
}
