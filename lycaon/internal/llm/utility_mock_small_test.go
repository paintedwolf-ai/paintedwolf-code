package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMockEnabled(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")

	if MockEnabled(nil) {
		t.Fatal("expected mock disabled without test client or env")
	}
	if !MockEnabled(NewMockProvider(nil)) {
		t.Fatal("expected mock enabled when test client injected")
	}
	t.Setenv("LYCAON_LLM_MOCK", "1")
	if !MockEnabled(nil) {
		t.Fatal("expected mock enabled when LYCAON_LLM_MOCK=1")
	}
}

func TestMockOnlyFromEnv(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")
	if MockOnlyFromEnv() {
		t.Fatal("expected false when unset")
	}
	t.Setenv("LYCAON_LLM_MOCK", "1")
	if !MockOnlyFromEnv() {
		t.Fatal("expected true for 1")
	}
	t.Setenv("LYCAON_LLM_MOCK", "true")
	if !MockOnlyFromEnv() {
		t.Fatal("expected true for true")
	}
	t.Setenv("LYCAON_LLM_MOCK", "0")
	if MockOnlyFromEnv() {
		t.Fatal("expected false for 0")
	}
}

func TestDefaultUtilityCallsFollowTheEnvironment(t *testing.T) {
	t.Setenv("LYCAON_DEV", "1")
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	if !UtilityCallsDefault.Enabled() {
		t.Fatal("provider utility calls disabled outside test LLM modes")
	}
	t.Setenv("LYCAON_LLM_MANUAL", "1")
	if UtilityCallsDefault.Enabled() {
		t.Fatal("provider utility calls enabled in manual harness mode")
	}
	t.Setenv("LYCAON_LLM_MANUAL", "")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	if UtilityCallsDefault.Enabled() {
		t.Fatal("provider utility calls enabled in mock mode")
	}
}

func TestProviderRejectionRuleYAML(t *testing.T) {
	cfg, err := decodeProviderConfig([]byte(`providers:
  - id: any-provider
    kind: openai-compatible
    rejection_reasons:
      - status: 403
        code_path: error.type
        code: payment_required
        reason: custom_payment_required
`))
	if err != nil {
		t.Fatalf("decode rejection rules: %v", err)
	}
	entry, err := resolveLocalEntry(cfg.Providers[0], nil)
	if err != nil {
		t.Fatalf("resolve rejection rules: %v", err)
	}
	// The common HTTP attempt retains structured data for every HTTP adapter.
	_, failure := providerretry.RunProviderAttempts(t.Context(), providerretry.ProviderAttempt{ //nolint:bodyclose // A failed attempt returns no response.
		ProviderID: entry.ID,
		Send: func(context.Context) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"error":{"type":"payment_required","message":"private diagnostics"}}`))}, nil
		},
	})
	got, ok := providerretry.AsProviderRequestRejected(rejectionReason(failure, entry.RejectionReasons))
	if !ok || got.Reason != "custom_payment_required" {
		t.Fatalf("custom provider mapping was not applied: %v", got)
	}
	copy := cloneCatalogEntry(entry)
	copy.RejectionReasons[0].Code = "changed"
	if entry.RejectionReasons[0].Code != "payment_required" {
		t.Fatal("catalog clone shared mutable rejection rules")
	}
}

func TestProviderRejectionRuleValidation(t *testing.T) {
	for _, rule := range []ProviderRejectionRule{
		{Status: 500, CodePath: "error.code", Code: "x", Reason: "x"},
		{Status: 403, CodePath: "error..code", Code: "x", Reason: "x"},
		{Status: 403, CodePath: "error.code", Reason: "x"},
	} {
		if validateRejectionRules([]ProviderRejectionRule{rule}) == nil {
			t.Fatalf("invalid rejection rule accepted: %+v", rule)
		}
	}
}

type namingProvider struct {
	namedStubProvider
	budgets []int
	failure error
}

func (p *namingProvider) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	p.budgets = append(p.budgets, req.MaxTokens)
	if len(p.budgets) == 1 {
		return nil, p.failure
	}
	return &modelcall.Completion{Content: "Inspect source indexing"}, nil
}

func TestNamingRecoversOnlyStructuredOutputExhaustion(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		retries bool
	}{
		"reasoning consumed output": {&failure.ProviderEmptyCompletionError{Terminal: true, Reason: "length"}, true},
		"truncated output":          {&failure.ProviderOutputTruncatedError{}, true},
		"ordinary empty response":   {&failure.ProviderEmptyCompletionError{Terminal: true, Reason: "stop"}, false},
		"unstructured message":      {errors.New("length max_tokens"), false},
		"cancellation":              {context.Canceled, false},
	} {
		t.Run(name, func(t *testing.T) {
			provider := &namingProvider{namedStubProvider: namedStubProvider{id: "lite"}, failure: tc.err}
			coordinator := &namedStubProvider{id: "coord"}
			summarizer := newFallbackTestSummarizer(t, provider, coordinator)
			summarizer.Plane = NewUtilityPlane()
			title, err := (PlaneNamer{Summarizer: summarizer}).Name(t.Context(), "Name the task", "Review indexing")
			if len(provider.budgets) == 0 || provider.budgets[0] < 1024 {
				t.Fatalf("reasoning has no completion allowance: %v", provider.budgets)
			}
			if tc.retries {
				if err != nil || title != "Inspect source indexing" || len(provider.budgets) != 2 || provider.budgets[1] <= provider.budgets[0] {
					t.Fatalf("recovery title=%q error=%v budgets=%v", title, err, provider.budgets)
				}
			} else if err == nil || len(provider.budgets) != 1 {
				t.Fatalf("unexpected replay: title=%q error=%v budgets=%v", title, err, provider.budgets)
			}
			if coordinator.calls != 0 {
				t.Fatal("naming spent coordinator capacity")
			}
		})
	}
}

// A Requested-class degrade must surface an error, never truncated text with
// a nil error — every caller reads a nil error as a real model answer.
func TestRequestedClassNeverReturnsTruncatedTextAsAnAnswer(t *testing.T) {
	prompt := strings.Repeat("secret-ish rationale prompt content. ", 40)
	r := &RegistrySummarizer{
		Fallback: compaction.TruncateSummarizer{},
		Class:    UtilityClassRequested,
	}

	out, err := r.degradeSummarize(context.Background(), "sys", prompt, 64, true, UtilityClassRequested, errors.New("lite slot down"))
	if err == nil {
		t.Fatalf("degradeSummarize returned text with no error for a Requested class: %q", out)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("degradeSummarize returned %q; a forbidden-truncate class must carry no text", out)
	}
}

// Quality is the one class that may degrade to truncated input.
func TestQualityClassStillAllowsTruncateFallback(t *testing.T) {
	prompt := strings.Repeat("curation candidate. ", 40)
	r := &RegistrySummarizer{
		Fallback: compaction.TruncateSummarizer{},
		Class:    UtilityClassQuality,
	}

	out, err := r.degradeSummarize(context.Background(), "sys", prompt, 64, true, UtilityClassQuality, errors.New("lite slot down"))
	if err != nil {
		t.Fatalf("degradeSummarize err = %v; Quality may truncate", err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("Quality class produced no truncated text")
	}
}

// A non-truncating fallback still runs for a forbidden-truncate class.
func TestRequestedClassStillUsesNonTruncatingFallback(t *testing.T) {
	r := &RegistrySummarizer{
		Fallback: llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "a real fallback answer"},
		Class:    UtilityClassRequested,
	}

	out, err := r.degradeSummarize(context.Background(), "sys", "prompt", 64, true, UtilityClassRequested, errors.New("lite slot down"))
	if err != nil {
		t.Fatalf("degradeSummarize err = %v; a non-truncating fallback must still run", err)
	}
	if out != "a real fallback answer" {
		t.Fatalf("out = %q want the fallback's answer", out)
	}
}

// UnavailableSummarizer carries no text a caller could mistake for output.
func TestUnavailableSummarizerReturnsErrorAndNoText(t *testing.T) {
	out, err := compaction.UnavailableSummarizer{}.Summarize(context.Background(), "sys", "prompt", 64)
	if err == nil {
		t.Fatal("UnavailableSummarizer returned a nil error")
	}
	if out != "" {
		t.Fatalf("out = %q want empty", out)
	}
}

func TestUtilityCallsPolicyOverridesEnvDefault(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("LYCAON_DEV", "1")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_LLM_MANUAL", "")

	svcDefault := startServiceWithFeed(t, nil, UtilityCallsDefault, false)
	svcEnabled := startServiceWithFeed(t, nil, UtilityCallsEnabled, true)
	svcDisabled := startServiceWithFeed(t, nil, UtilityCallsDisabled, false)

	if svcDefault.UtilityCallsEnabled() || svcDefault.modelFeedRefreshCancel != nil {
		t.Fatal("default host should respect LYCAON_LLM_MOCK=1 and skip model-feed refresh startup")
	}
	if !svcEnabled.UtilityCallsEnabled() || svcEnabled.modelFeedRefreshCancel == nil {
		t.Fatal("UtilityCallsEnabled host must permit utility calls and start model-feed refresh even under LYCAON_LLM_MOCK=1")
	}
	if svcDisabled.UtilityCallsEnabled() || svcDisabled.modelFeedRefreshCancel != nil {
		t.Fatal("UtilityCallsDisabled host must disable utility calls and skip model-feed refresh startup")
	}

	// Verify concurrent reads across both live hosts remain isolated.
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		for range 100 {
			if !svcEnabled.UtilityCallsEnabled() {
				t.Errorf("svcEnabled must permit utility calls even under LYCAON_LLM_MOCK=1")
				return
			}
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		for range 100 {
			if svcDisabled.UtilityCallsEnabled() {
				t.Errorf("svcDisabled must disable utility calls")
				return
			}
		}
	}()
	<-done
	<-done

	t.Setenv("LYCAON_LLM_MOCK", "")
	if !svcDefault.UtilityCallsEnabled() {
		t.Fatal("default host policy should enable utility calls without mock env")
	}
	if svcDisabled.UtilityCallsEnabled() {
		t.Fatal("svcDisabled must stay disabled even without mock env")
	}
}

func TestUtilityRequestStampsProducerKindAndPreservesPurpose(t *testing.T) {
	r := &RegistrySummarizer{
		Purpose:      "compaction",
		ProducerKind: modelcall.ProducerCompactionInitial,
	}
	ctx := modelcall.WithSessionProducerKind(context.Background(), modelcall.ProducerCompactionRetry)
	req := r.utilityRequest(ctx, modelcall.CompletionRequest{})
	if req.Debug.Purpose != "compaction" {
		t.Fatalf("Purpose = %q want compaction", req.Debug.Purpose)
	}
	if req.Debug.ProducerKind != modelcall.ProducerCompactionRetry {
		t.Fatalf("ProducerKind = %q want compaction_retry", req.Debug.ProducerKind)
	}
}

func TestUtilityResidualBudgetRefusesBeforeProviderSend(t *testing.T) {
	provider := &namedStubProvider{id: "tiny-lite"}
	reg := newTestRegistry()
	reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: map[string]modelcall.Provider{"tiny-lite": provider},
		Entries: map[string]CatalogEntry{
			"tiny-lite": {
				ID:     "tiny-lite",
				Kind:   "openai",
				Models: []modelinfo.Entry{{ID: "tiny-model", ContextLength: 2048, MaxTokens: 512}},
			},
		},
	}))
	if got := reg.ContextLength("tiny-lite", "tiny-model"); got != 2048 {
		t.Fatalf("ContextLength = %d, want 2048", got)
	}
	sum := &RegistrySummarizer{
		Registry:     reg,
		Purpose:      "warm_seed",
		ProducerKind: modelcall.ProducerWarmSeed,
		Class:        UtilityClassOverlay,
	}
	hugePrompt := strings.Repeat("oversized utility payload segment ", 400)
	_, err := sum.completeUtility(context.Background(), provider, "tiny-model", modelcall.CompletionRequest{
		Model:     "tiny-model",
		MaxTokens: 256,
		Messages:  []api.Message{{Role: api.MessageRoleUser, Content: hugePrompt}},
	})
	var tooSmall *failure.ProviderContextTooSmallError
	if !errors.As(err, &tooSmall) {
		t.Fatalf("completeUtility err = %v, want ProviderContextTooSmallError", err)
	}
	if provider.calls != 0 {
		t.Fatalf("provider.calls = %d, want 0 before send refusal", provider.calls)
	}
}

// An unstamped utility request is bounded like any residual producer, and a
// kind the registry does not declare is refused; neither reaches the wire.
func TestUtilityBudgetGateCoversUnstampedAndRefusesUnregisteredProducers(t *testing.T) {
	provider := &namedStubProvider{id: "tiny-lite"}
	reg := newTestRegistry()
	reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: map[string]modelcall.Provider{"tiny-lite": provider},
		Entries: map[string]CatalogEntry{
			"tiny-lite": {ID: "tiny-lite", Kind: "openai", Models: []modelinfo.Entry{{ID: "tiny-model", ContextLength: 2048, MaxTokens: 512}}},
		},
	}))
	huge := []api.Message{{Role: api.MessageRoleUser, Content: strings.Repeat("oversized utility payload segment ", 400)}}

	unstamped := &RegistrySummarizer{Registry: reg, Purpose: "commit_draft", Class: UtilityClassRequested}
	_, err := unstamped.completeUtility(context.Background(), provider, "tiny-model", modelcall.CompletionRequest{Model: "tiny-model", MaxTokens: 256, Messages: huge})
	var tooSmall *failure.ProviderContextTooSmallError
	if !errors.As(err, &tooSmall) {
		t.Fatalf("unstamped oversized request err = %v, want ProviderContextTooSmallError", err)
	}

	unregistered := &RegistrySummarizer{Registry: reg, Purpose: "x", ProducerKind: "unregistered_producer", Class: UtilityClassRequested}
	_, err = unregistered.completeUtility(context.Background(), provider, "tiny-model", modelcall.CompletionRequest{
		Model: "tiny-model", MaxTokens: 16, Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
	})
	if err == nil || errors.As(err, &tooSmall) {
		t.Fatalf("unregistered producer err = %v, want a refusal", err)
	}
	if provider.calls != 0 {
		t.Fatalf("provider.calls = %d, want 0", provider.calls)
	}
	if _, err := (&Service{}).Namer("undeclared_purpose", "", "", "").Name(context.Background(), "s", "u"); err == nil {
		t.Fatal("a namer for an undeclared purpose named without error")
	}
}
