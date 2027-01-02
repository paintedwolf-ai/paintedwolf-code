package llm

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type scriptedUtilityProvider struct {
	id            string
	completeCalls atomic.Int64
	streamCalls   atomic.Int64
	completeFn    func(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error)
	streamFn      func(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error)
}

func (p *scriptedUtilityProvider) ID() string { return p.id }
func (p *scriptedUtilityProvider) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: p.id}}
}
func (p *scriptedUtilityProvider) Profile() providerprofile.Profile {
	return providerprofile.Profile{UtilitySingleFlight: true}
}

func (p *scriptedUtilityProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	p.completeCalls.Add(1)
	if p.completeFn != nil {
		return p.completeFn(ctx, req)
	}
	return &modelcall.Completion{Content: "ok"}, nil
}

func (p *scriptedUtilityProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	p.streamCalls.Add(1)
	if p.streamFn != nil {
		return p.streamFn(ctx, req)
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: "ok", Done: true}
	close(ch)
	return ch, nil
}

func newDualProviderSummarizer(t *testing.T, lite, coord modelcall.Provider, class UtilityClass) *RegistrySummarizer {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	policy := newPolicyFixture(t, ModelPolicy{
		Lite:        ModelRef{ProviderID: lite.ID(), Model: lite.ID()},
		Coordinator: ModelRef{ProviderID: coord.ID(), Model: coord.ID()},
	})
	reg := newTestRegistry()
	testutil.FailErr(t, "register lite", reg.Register(lite))
	testutil.FailErr(t, "register coord", reg.Register(coord))
	return &RegistrySummarizer{
		Registry: reg,
		Policy:   policy,
		Scope:    SettingsScopeGlobal,
		Purpose:  "tool_activity",
		Class:    class,
		Plane:    NewUtilityPlane(),
	}
}

func TestSummarizeRequiredPreservesDualStageFailureAndRespectsRequestedFallback(t *testing.T) {
	liteErr := errors.New("lite upstream 502")
	coordErr := errors.New("coordinator upstream 503")
	lite := &scriptedUtilityProvider{
		id: "lite",
		completeFn: func(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
			return nil, liteErr
		},
	}
	coord := &scriptedUtilityProvider{
		id: "coord",
		completeFn: func(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
			return &modelcall.Completion{Content: "Coordinator rescued summary."}, nil
		},
	}
	r := newDualProviderSummarizer(t, lite, coord, UtilityClassRequested)
	out, err := r.SummarizeRequired(t.Context(), "sys", "usr", 80)
	testutil.FailErr(t, "coordinator rescue", err)
	if out != "Coordinator rescued summary." || lite.completeCalls.Load() != 1 || coord.completeCalls.Load() != 1 {
		t.Fatalf("out=%q lite=%d coord=%d", out, lite.completeCalls.Load(), coord.completeCalls.Load())
	}

	coord.completeFn = func(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
		return nil, coordErr
	}
	_, err = r.SummarizeRequired(t.Context(), "sys", "usr", 80)
	if !errors.Is(err, liteErr) || !errors.Is(err, coordErr) {
		t.Fatalf("expected both stage errors preserved, got %v", err)
	}
	var dual *SummarizerFallbackError
	if !errors.As(err, &dual) || !errors.Is(dual.Selected, coordErr) {
		t.Fatalf("expected SummarizerFallbackError selecting coordinator failure, got %+v", dual)
	}
}

func TestExpiredCallerAndScreenRefusalSkipCoordinatorAndStreamFallbacks(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	lite := &scriptedUtilityProvider{
		id: "lite",
		completeFn: func(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
			cancel(context.DeadlineExceeded)
			return nil, context.DeadlineExceeded
		},
	}
	coord := &scriptedUtilityProvider{id: "coord"}
	r := newDualProviderSummarizer(t, lite, coord, UtilityClassRequested)
	if _, err := r.SummarizeRequired(ctx, "sys", "usr", 80); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired lite call err = %v", err)
	}
	if coord.completeCalls.Load() != 0 {
		t.Fatalf("expired caller invoked coordinator fallback %d times", coord.completeCalls.Load())
	}

	// Already-expired context never invokes primary or fallback.
	if _, err := r.SummarizeRequired(ctx, "sys", "usr", 80); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-expired caller err = %v", err)
	}
	if lite.completeCalls.Load() != 1 || coord.completeCalls.Load() != 0 {
		t.Fatalf("pre-expired caller made calls: lite=%d coord=%d", lite.completeCalls.Load(), coord.completeCalls.Load())
	}

	// Screen refusal is terminal across both coordinator fallback and streaming fallback.
	screenLite := &scriptedUtilityProvider{
		id: "lite-screen",
		completeFn: func(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
			return nil, ErrModelRequestSecretWithheld
		},
		streamFn: func(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			return nil, ErrModelRequestSecretWithheld
		},
	}
	screenCoord := &scriptedUtilityProvider{id: "coord-screen"}
	sr := newDualProviderSummarizer(t, screenLite, screenCoord, UtilityClassRequested)
	if _, err := sr.SummarizeRequired(t.Context(), "sys", "usr", 80); !errors.Is(err, ErrModelRequestSecretWithheld) {
		t.Fatalf("screen refusal err = %v", err)
	}
	if screenCoord.completeCalls.Load() != 0 {
		t.Fatalf("screen refusal invoked coordinator %d times", screenCoord.completeCalls.Load())
	}
	screenLite.completeCalls.Store(0)
	if _, err := sr.SummarizeStream(t.Context(), "sys", "usr", 80, nil); !errors.Is(err, ErrModelRequestSecretWithheld) {
		t.Fatalf("stream screen refusal err = %v", err)
	}
	if screenLite.completeCalls.Load() != 0 || screenCoord.completeCalls.Load() != 0 {
		t.Fatalf("stream screen refusal fell back: liteComplete=%d coord=%d", screenLite.completeCalls.Load(), screenCoord.completeCalls.Load())
	}
}

func TestEvidenceDeadlineRetainsPhaseAndCancellationIdentity(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "blocking", true: "streaming"}[streaming], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			screen := NewModelSecretScreen(&secretmatch.Matcher{}, nil)
			screen.SetManagedSecretEvidence(func(context.Context, string, string) ([]secretmatch.Remembered, error) {
				cancel()
				return nil, context.DeadlineExceeded
			})
			inner := &scriptedUtilityProvider{id: "lite"}
			screened := &secretScreenedProvider{
				inner:       inner,
				destination: ScreenDestination{ID: "lite", ProviderID: "lite"},
				screen:      screen,
			}
			coord := &scriptedUtilityProvider{id: "coord"}
			r := newDualProviderSummarizer(t, screened, coord, UtilityClassRequested)
			r.ProjectID = "proj-1"

			var err error
			if streaming {
				_, err = r.SummarizeStream(ctx, "sys", "usr", 80, nil)
			} else {
				_, err = r.SummarizeRequired(ctx, "sys", "usr", 80)
			}
			var waitErr *ModelEvidenceWaitError
			if !errors.As(err, &waitErr) || waitErr.Stage != secretmatch.FaultStageManagedSecretStore {
				t.Fatalf("lost evidence reconciliation phase: %v", err)
			}
			if SecretScreenBlocked(err) {
				t.Fatalf("caller cancellation misclassified as screen fault: %v", err)
			}
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, context.Canceled) {
				t.Fatalf("lost deadline or cancellation identity: %v", err)
			}
			if inner.completeCalls.Load() != 0 || inner.streamCalls.Load() != 0 || coord.completeCalls.Load() != 0 {
				t.Fatalf("dispatched after evidence deadline: innerComplete=%d innerStream=%d coord=%d",
					inner.completeCalls.Load(), inner.streamCalls.Load(), coord.completeCalls.Load())
			}
		})
	}

	prepCtx, prepCancel := context.WithCancel(t.Context())
	prepScreen := NewModelSecretScreen(&secretmatch.Matcher{}, nil)
	prepScreen.SetManagedSecretEvidence(func(context.Context, string, string) ([]secretmatch.Remembered, error) {
		prepCancel()
		return nil, context.DeadlineExceeded
	})
	_, prepErr := prepScreen.ScreenPreparation(prepCtx, modelcall.CompletionRequest{Debug: modelcall.RequestDebug{ProjectID: "proj-1"}})
	var prepWait *ModelEvidenceWaitError
	if !errors.As(prepErr, &prepWait) || prepWait.Stage != secretmatch.FaultStageManagedSecretStore || !errors.Is(prepErr, context.DeadlineExceeded) || !errors.Is(prepErr, context.Canceled) {
		t.Fatalf("ScreenPreparation lost phase or cancellation identity: %v", prepErr)
	}
}

func TestSummarizerPolicyAndUnconfiguredHelpers(t *testing.T) {
	lite := &scriptedUtilityProvider{id: "lite"}
	coord := &scriptedUtilityProvider{id: "coord"}
	r := newDualProviderSummarizer(t, lite, coord, UtilityClassOverlay)
	rev, err := r.SummaryRevision(t.Context())
	testutil.FailErr(t, "SummaryRevision", err)
	if rev == "" {
		t.Fatal("empty summary revision")
	}
	if budget := r.SummaryBudget(t.Context()); budget.Input != 0 || budget.Output != 0 {
		t.Fatalf("unexpected unconfigured-window summary budget: %+v", budget)
	}
	fedReg, _ := feedOnlyRegistry(t, 32768, "[]")
	fedPolicy := newPolicyFixture(t, ModelPolicy{
		Lite:        ModelRef{ProviderID: "hosted", Model: feedOnlyModel},
		Coordinator: ModelRef{ProviderID: "hosted", Model: feedOnlyModel},
	})
	fedSummarizer := &RegistrySummarizer{Registry: fedReg, Policy: fedPolicy, Scope: SettingsScopeGlobal}
	if budget := fedSummarizer.SummaryBudget(t.Context()); budget.Input <= 0 || budget.Output <= 0 {
		t.Fatalf("unexpected configured-window summary budget: %+v", budget)
	}
	empty := &RegistrySummarizer{}
	if _, err := empty.SummarizeRequired(t.Context(), "sys", "usr", 40); !IsUnavailableUtilityError(err) {
		t.Fatalf("expected unavailable utility error, got %v", err)
	}
	if !UtilityBudgetExceeded(&utilityBudgetExceededError{cause: context.DeadlineExceeded}) {
		t.Fatal("UtilityBudgetExceeded returned false for utilityBudgetExceededError")
	}
}

type errOnlyProvider struct {
	id  string
	err error
}

func (p *errOnlyProvider) ID() string                       { return p.id }
func (p *errOnlyProvider) Models() []modelcall.ModelInfo    { return []modelcall.ModelInfo{{ID: "m1"}} }
func (p *errOnlyProvider) Profile() providerprofile.Profile { return providerprofile.Profile{} }
func (p *errOnlyProvider) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, p.err
}
func (p *errOnlyProvider) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, p.err
}

func TestSummarizerFailureSelectionStreamAndPolicyEdges(t *testing.T) {
	// unconfiguredUtilityError empty vs detailed text + Unwrap.
	emptyUnconf := newUnconfiguredUtilityError("")
	if emptyUnconf.Error() != ErrUtilityProviderUnconfigured.Error() || !IsUnavailableUtilityError(emptyUnconf) {
		t.Fatalf("empty unconfigured err = %v", emptyUnconf)
	}
	detailUnconf := newUnconfiguredUtilityError("lite slot missing")
	if detailUnconf.Error() != "lite slot missing" || !errors.Is(detailUnconf, ErrUtilityProviderUnconfigured) {
		t.Fatalf("detailed unconfigured err = %v", detailUnconf)
	}

	// SummarizerFallbackError formatting, nil receiver, and cause priority.
	var nilFallback *SummarizerFallbackError
	if nilFallback.Error() != "" || nilFallback.Unwrap() != nil {
		t.Fatalf("nil fallback err = %q / %v", nilFallback.Error(), nilFallback.Unwrap())
	}
	rawFmt := (&SummarizerFallbackError{
		PrimaryProvider: "p1", PrimaryModel: "m1", PrimaryErr: errors.New("p-boom"),
		FallbackProvider: "p2", FallbackModel: "m2", FallbackErr: errors.New("f-boom"),
	}).Error()
	if !strings.Contains(rawFmt, "lite (p1/m1)") || !strings.Contains(rawFmt, "fallback (p2/m2)") {
		t.Fatalf("raw fallback format = %q", rawFmt)
	}

	primaryRateErr := errors.New("rate limit")
	screenBlocked := ErrModelRequestSecretWithheld
	if got := selectSummarizerCause(primaryRateErr, nil); !errors.Is(got, primaryRateErr) {
		t.Fatalf("nil fallback cause = %v", got)
	}
	if got := selectSummarizerCause(nil, primaryRateErr); !errors.Is(got, primaryRateErr) {
		t.Fatalf("nil primary cause = %v", got)
	}
	fbScreen := newSummarizerFallbackError("p1", "m1", primaryRateErr, "p2", "m2", screenBlocked)
	if !errors.Is(fbScreen, ErrModelRequestSecretWithheld) || fbScreen.Error() != screenBlocked.Error() {
		t.Fatalf("fallback screen cause = %v", fbScreen)
	}
	primScreen := newSummarizerFallbackError("p1", "m1", screenBlocked, "p2", "m2", primaryRateErr)
	if !errors.Is(primScreen, ErrModelRequestSecretWithheld) || len(primScreen.Unwrap()) != 2 {
		t.Fatalf("primary screen cause = %v", primScreen)
	}
	fbUnavail := newSummarizerFallbackError("p1", "m1", primaryRateErr, "p2", "m2", ErrLiteUnavailable)
	if !errors.Is(fbUnavail.Selected, primaryRateErr) {
		t.Fatalf("unavailable fallback hid primary failure: %v", fbUnavail.Selected)
	}

	// preserveCallerContextError edges.
	baseErr := errors.New("io fault")
	if got := preserveCallerContextError(baseErr, nil); !errors.Is(got, baseErr) {
		t.Fatalf("nil ctxErr altered err: %v", got)
	}
	if got := preserveCallerContextError(nil, context.Canceled); !errors.Is(got, context.Canceled) {
		t.Fatalf("nil err lost ctxErr: %v", got)
	}
	joined := preserveCallerContextError(baseErr, context.DeadlineExceeded)
	if !errors.Is(joined, baseErr) || !errors.Is(joined, context.DeadlineExceeded) {
		t.Fatalf("joined err missing both causes: %v", joined)
	}
	if got := preserveCallerContextError(context.DeadlineExceeded, context.DeadlineExceeded); !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("already-matching deadline wrapped twice: %v", got)
	}

	// SummaryRevision & SummaryBudget with nil policy / unconfigured registry.
	emptyReg := newUnconfiguredRegistry()
	unconfSum := &RegistrySummarizer{Registry: emptyReg, Class: UtilityClassRequested}
	rev, err := unconfSum.SummaryRevision(t.Context())
	testutil.FailErr(t, "SummaryRevision nil policy", err)
	if rev != "local" {
		t.Fatalf("SummaryRevision = %q, want local", rev)
	}
	if bud := unconfSum.SummaryBudget(t.Context()); bud.Input != 0 || bud.Output != 0 {
		t.Fatalf("unconfigured SummaryBudget = %+v", bud)
	}

	// SummarizeStreamOnce + SummarizeRequired unconfigured, canceled, and coordinator-fallback error paths.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := unconfSum.SummarizeStreamOnce(canceledCtx, "s", "u", 32, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SummarizeStreamOnce err = %v", err)
	}
	if _, err := unconfSum.SummarizeRequired(canceledCtx, "s", "u", 32); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SummarizeRequired err = %v", err)
	}
	if _, err := unconfSum.SummarizeStreamOnce(t.Context(), "s", "u", 32, nil); !IsUnavailableUtilityError(err) {
		t.Fatalf("unconfigured SummarizeStreamOnce err = %v", err)
	}
	if _, err := unconfSum.SummarizeRequired(t.Context(), "s", "u", 32); !IsUnavailableUtilityError(err) {
		t.Fatalf("unconfigured SummarizeRequired err = %v", err)
	}

	// Unconfigured lite + failing coordinator fallback preserves SummarizerFallbackError.
	coordFail := &errOnlyProvider{id: "coord-fail", err: ErrModelRequestSecretWithheld}
	coordReg := newUnconfiguredRegistry()
	testutil.FailErr(t, "register coord-fail", coordReg.Register(coordFail))
	pol := newPolicyFixture(t, ModelPolicy{
		Lite:        ModelRef{ProviderID: "missing-lite", Model: "m0"},
		Coordinator: ModelRef{ProviderID: "coord-fail", Model: "m1"},
	})
	fbSum := &RegistrySummarizer{
		Registry: coordReg, Policy: pol, Scope: SettingsScopeGlobal, Class: UtilityClassRequested,
	}
	if _, err := fbSum.SummarizeRequired(t.Context(), "s", "u", 32); !SecretScreenBlocked(err) {
		t.Fatalf("expected secret-blocked coordinator fallback err, got %v", err)
	}
}

func newUnconfiguredRegistry() *Registry {
	reg := &Registry{}
	reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{}))
	reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	return reg
}

func TestSummarizeRetryWithoutFormatPreservesSecretScreenBlock(t *testing.T) {
	calls := 0
	lite := &scriptedUtilityProvider{
		id: "lite",
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			calls++
			if calls == 1 {
				if req.ResponseFormat == nil {
					t.Fatal("first call must request structured response format")
				}
				return nil, &providerretry.ProviderHTTPError{
					Status:  http.StatusBadRequest,
					Message: "response_format not supported",
				}
			}
			if req.ResponseFormat != nil {
				t.Fatal("retry call must omit response format")
			}
			return nil, ErrModelRequestSecretWithheld
		},
	}
	coord := &scriptedUtilityProvider{id: "coord"}
	summarizer := newDualProviderSummarizer(t, lite, coord, UtilityClassRequested)

	ctx := compaction.WithSummaryFormat(t.Context())
	_, err := summarizer.Summarize(ctx, "system", "user", 128)
	if !SecretScreenBlocked(err) {
		t.Fatalf("Summarize error = %v, want SecretScreenBlocked error from retry", err)
	}
	if calls != 2 {
		t.Fatalf("lite calls = %d, want 2", calls)
	}
}
