package llm

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type preparationCapture struct {
	thinkingCaptureProvider
	prepared []modelcall.CompletionRequest
}

func (p *preparationCapture) PrepareContext(_ context.Context, req modelcall.CompletionRequest) (modelcall.ContextPreparation, error) {
	p.prepared = append(p.prepared, req)
	return modelcall.ContextPreparation{PreparedTokens: 2}, nil
}

type nonPreparingProvider struct{ thinkingCaptureProvider }

// Preparation runs only through an adapter that prepares context, whatever
// the instance's kind, and only for a configured instance.
func TestContextPreparationFollowsTheAdapter(t *testing.T) {
	for _, preparing := range []bool{true, false} {
		capture := &preparationCapture{}
		var adapter modelcall.Provider = &nonPreparingProvider{}
		if preparing {
			adapter = capture
		}
		registry := newTestRegistry()
		registry.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
			Providers:  map[string]modelcall.Provider{"p": &loggingProvider{inner: adapter}},
			Entries:    map[string]CatalogEntry{"p": {ID: "p", Kind: "openai-compatible"}},
			Configured: map[string]bool{"p": true},
		}))
		if registry.CanPrepareContext("p") != preparing || registry.CanPrepareContext("missing") {
			t.Fatalf("preparing adapter %v: eligibility did not follow the adapter", preparing)
		}
		registry.SetOutboundSecretScreen(NewModelSecretScreen(modelScreenMatcher(t), nil))
		result, err := registry.PrepareContext(t.Context(), &ModelSelection{ProviderID: "p", Model: "m"}, modelcall.CompletionRequest{
			Messages: []api.Message{{Role: api.MessageRoleSystem, Content: "Instructions", PromptCacheBreakpoint: api.PromptCacheTierStanding}},
		})
		testutil.FailErr(t, "prepare selected context", err)
		if len(capture.calls) != 0 {
			t.Fatal("preparation generated a completion")
		}
		if preparing && (result.PreparedTokens != 2 || len(capture.prepared) != 1 || capture.prepared[0].Model != "m") {
			t.Fatalf("preparation = %+v; calls = %d", result, len(capture.prepared))
		}
		if !preparing && result.PreparedTokens != 0 {
			t.Fatalf("a non-preparing adapter reported preparation %+v", result)
		}
		if preparing {
			before := len(capture.prepared)
			refused, err := registry.PrepareContext(t.Context(), &ModelSelection{ProviderID: "p", Model: "m"}, modelSecretRequest())
			testutil.FailErr(t, "prepare refused secret context", err)
			if refused.PreparedTokens != 0 || len(capture.prepared) != before {
				t.Fatalf("refused screen prepared context: result=%+v calls=%d (before=%d)", refused, len(capture.prepared), before)
			}
		}
	}
}

// Only the bundled runtime prepares context; no network adapter does, so
// preparation never sends a candidate prompt to an external provider.
func TestNoNetworkAdapterPreparesContext(t *testing.T) {
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	for _, kind := range kinds.Names() {
		if spec, _ := kinds.Lookup(kind); spec.BundledRuntime() {
			continue
		}
		if _, ok := contextPreparer(buildFaultConformanceProvider(t, kind, "http://127.0.0.1:9")); ok {
			t.Errorf("%s: a network adapter prepares context", kind)
		}
	}
}

func TestPreparationScreenNeverAsksOrAdopts(t *testing.T) {
	screen := NewModelSecretScreen(modelScreenMatcher(t), func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		t.Fatal("preparation asked for approval")
		return secretmatch.Resolution{}, nil
	})
	screen.SetManagedSecretAdopter(func(context.Context, ManagedSecretAdoptRequest) (string, error) {
		t.Fatal("preparation adopted a secret")
		return "", nil
	})
	allowed, err := screen.ScreenPreparation(t.Context(), modelSecretRequest())
	testutil.FailErr(t, "inspect protected candidate", err)
	if allowed {
		t.Fatal("protected candidate was prepared")
	}
	allowed, err = screen.ScreenPreparation(t.Context(), modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Ordinary text"}}})
	testutil.FailErr(t, "inspect clear candidate", err)
	if !allowed {
		t.Fatal("clear candidate was skipped")
	}
}

func TestPreparationScreenRefreshFailureSkipsCandidate(t *testing.T) {
	screen := NewModelSecretScreen(modelScreenMatcher(t), nil)
	failure := errors.New("unavailable evidence")
	screen.SetManagedSecretEvidence(func(_ context.Context, project, root string) ([]secretmatch.Remembered, error) {
		if project != "proj-1" || root != "sess-1" {
			t.Fatalf("evidence scope = %q/%q", project, root)
		}
		return nil, failure
	})
	allowed, err := screen.ScreenPreparation(t.Context(), modelSecretRequest())
	if allowed || !errors.Is(err, failure) {
		t.Fatalf("evidence failure: allowed=%v error=%v", allowed, err)
	}
}

func TestContextPreparationEligibilityWithoutConfiguration(t *testing.T) {
	var absent *Registry
	if absent.CanPrepareContext("nativegen") || newTestRegistry().CanPrepareContext("nativegen") {
		t.Fatal("unconfigured runtime admitted preparation")
	}
}
