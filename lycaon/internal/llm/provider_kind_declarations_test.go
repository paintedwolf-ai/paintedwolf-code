package llm

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/testutil"
)

func declaredKinds(t *testing.T) *providerkind.Catalog {
	t.Helper()
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	return kinds
}

// The adapter registry and the kind catalog name the same set, so no declared
// kind lacks an adapter and no adapter serves an undeclared kind.
func TestAdapterRegistryMatchesDeclaredKinds(t *testing.T) {
	adapters := slices.Sorted(maps.Keys(driverConstructors))
	if declared := declaredKinds(t).Names(); !slices.Equal(adapters, declared) {
		t.Fatalf("adapter kinds = %v, declared kinds = %v", adapters, declared)
	}
}

func TestUndeclaredKindHasNoAdapter(t *testing.T) {
	_, err := driverFactories.Build(t.Context(), "undeclared-kind", providerBuild{entry: CatalogEntry{ID: "x", Kind: "undeclared-kind"}})
	if err == nil {
		t.Fatal("an undeclared kind built an adapter")
	}
}

func TestKindTemplatesCarryTheDeclaredFacts(t *testing.T) {
	catalog, err := NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "NewProviderCatalogAt", err)
	templates := catalog.KindTemplates()
	if len(templates) == 0 {
		t.Fatal("no kind templates")
	}
	for _, tmpl := range templates {
		spec, ok := providerkind.Lookup(tmpl.Kind)
		if !ok {
			t.Errorf("template kind %q is not declared", tmpl.Kind)
			continue
		}
		if tmpl.PickerGroup != spec.PickerGroup || tmpl.RequiresDeployments != spec.RequiresDeployments() ||
			tmpl.RequiresAccountID != spec.RequiresAccountID || tmpl.APIKeyOptional != spec.APIKeyOptional {
			t.Errorf("%s template = %+v, declared %+v", tmpl.Kind, tmpl, spec)
		}
	}
}

// Adaptive orchestration effort validates exactly where the kind declares it.
func TestAdaptiveEffortFollowsTheDeclaredKind(t *testing.T) {
	for _, name := range declaredKinds(t).Names() {
		spec, _ := providerkind.Lookup(name)
		for _, effort := range []string{"low", "medium", "high"} {
			err := ProviderEntry{ID: name, Kind: name, AdaptiveOrchestrationEffort: effort}.validateThinkingControls()
			if (err == nil) != spec.AdaptiveOrchestrationEffort {
				t.Errorf("%s effort %q: err = %v, declared %v", name, effort, err, spec.AdaptiveOrchestrationEffort)
			}
		}
	}
}

// Endpoint validation accepts a resource root for every declared network kind,
// refuses a path exactly where the kind derives its chat base from the root,
// and refuses a kind the catalog does not declare.
func TestEndpointValidationFollowsTheDeclaredChatBase(t *testing.T) {
	for _, name := range declaredKinds(t).Names() {
		spec, _ := providerkind.Lookup(name)
		if spec.BundledRuntime() {
			if ValidateProviderProtocolBase(name, "https://host.example") == nil {
				t.Errorf("%s: the bundled runtime accepted a network endpoint", name)
			}
			continue
		}
		if err := ValidateProviderProtocolBase(name, "https://host.example"); err != nil {
			t.Errorf("%s: resource root refused: %v", name, err)
		}
		withPath := ValidateProviderProtocolBase(name, "https://host.example/v1") != nil
		if withPath != (spec.ChatBaseURL == providerkind.ChatBaseURLResourceRootOpenAIV1) {
			t.Errorf("%s: endpoint with a path refused = %v, chat_base_url %q", name, withPath, spec.ChatBaseURL)
		}
		entry := CatalogEntry{ID: name, Kind: name, BaseURL: "https://host.example"}
		if got := chatBaseURL(entry); got != spec.ChatBase(entry.BaseURL) {
			t.Errorf("%s: chat base %q, declared %q", name, got, spec.ChatBase(entry.BaseURL))
		}
	}
	if ValidateProviderProtocolBase("undeclared-kind", "https://host.example") == nil {
		t.Error("an undeclared kind validated")
	}
}

func TestReloadRefusesUndeclaredKinds(t *testing.T) {
	t.Run("ship template", func(t *testing.T) {
		stageShipProviders(t, `providers:
  - id: undeclared-kind
    kind: undeclared-kind
    base_url: https://host.example
    api_key_env: ""
    models: []
    http_retry:
      max_retries: 0
      max_wait_ms: 1000
      backoff_ms: []
      statuses: [429]
      wait_headers: [Retry-After]
`)
		_, err := NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
		var undeclared *UndeclaredKindError
		if !errors.As(err, &undeclared) || undeclared.Kind != "undeclared-kind" {
			t.Fatalf("err = %v, want UndeclaredKindError for undeclared-kind", err)
		}
	})
	t.Run("stored instance", func(t *testing.T) {
		local := filepath.Join(t.TempDir(), "providers.local.yaml")
		testutil.FailErr(t, "write local providers", os.WriteFile(local, []byte(`providers:
  - id: mine
    kind: undeclared-kind
    base_url: https://host.example
`), 0o600))
		_, err := NewProviderCatalogAt(local)
		var undeclared *UndeclaredKindError
		if !errors.As(err, &undeclared) || undeclared.Kind != "undeclared-kind" {
			t.Fatalf("err = %v, want UndeclaredKindError for undeclared-kind", err)
		}
	})
}
