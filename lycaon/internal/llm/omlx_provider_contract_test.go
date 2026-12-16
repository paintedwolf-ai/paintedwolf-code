package llm_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// oMLX is a keyless local provider with typed model discovery.
func TestBundledProvidersIncludeOMLX(t *testing.T) {

	cfg, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "llm.LoadProviderConfig failed", err)
	var omlx *llm.ProviderEntry
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == "omlx" {
			omlx = &cfg.Providers[i]
			break
		}
	}
	if omlx == nil {
		t.Fatal("bundled providers missing omlx")
	}
	if omlx.BaseURL != "http://localhost:8000/v1" {
		t.Fatalf("base_url = %q, want http://localhost:8000/v1", omlx.BaseURL)
	}
	if omlx.APIKeyEnv != "" {
		t.Fatalf("api_key_env = %q, want keyless", omlx.APIKeyEnv)
	}
	if len(omlx.Platforms) != 1 || omlx.Platforms[0] != string(hostos.CatalogMacOS) {
		t.Fatalf("platforms = %#v, want [macos]", omlx.Platforms)
	}

	t.Setenv("LYCAON_TEST", "1")
	t.Cleanup(llm.SetHostProductPlatformForTest(string(hostos.CatalogMacOS)))

	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "create provider catalog", err)
	testutil.FailErr(t, "add omlx provider", catalog.Put(*omlx))
	testutil.FailErr(t, "reload provider catalog", catalog.Reload())
	registry, err := llm.NewRegistry(t.Context(), catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "llm.NewRegistry failed", err)

	if !registry.IsConfigured("omlx") {
		t.Fatal("expected keyless omlx to be configured without a key")
	}

	var meta *struct {
		toolCalls    bool
		requiresAuth bool
		platforms    []string
	}
	for _, p := range registry.List(t.Context()) {
		if p.ID == "omlx" {
			meta = &struct {
				toolCalls    bool
				requiresAuth bool
				platforms    []string
			}{toolCalls: p.Features.ToolCalls, requiresAuth: p.RequiresAPIKey, platforms: p.Platforms}
			break
		}
	}
	if meta == nil {
		t.Fatal("registry.List missing omlx on macos")
	}
	if meta.requiresAuth {
		t.Fatal("omlx should be keyless (requires_api_key=false)")
	}
	if !meta.toolCalls {
		t.Fatal("omlx should report tool-call capability (OpenAI-compatible driver)")
	}
	if len(meta.platforms) != 1 || meta.platforms[0] != string(hostos.CatalogMacOS) {
		t.Fatalf("list platforms = %#v, want [macos]", meta.platforms)
	}

	kinds := catalog.KindTemplates()
	foundKind := false
	for _, k := range kinds {
		if k.Kind == "omlx" {
			foundKind = true
			if len(k.Platforms) != 1 || k.Platforms[0] != string(hostos.CatalogMacOS) {
				t.Fatalf("kind platforms = %#v, want [macos]", k.Platforms)
			}
			break
		}
	}
	if !foundKind {
		t.Fatal("KindTemplates missing omlx on macos")
	}

	t.Cleanup(llm.SetHostProductPlatformForTest(string(hostos.CatalogLinux)))
	catalogLinux, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "linux catalog", err)
	for _, k := range catalogLinux.KindTemplates() {
		if k.Kind == "omlx" {
			t.Fatal("KindTemplates must hide omlx on linux")
		}
	}
	regLinux, err := llm.NewRegistry(t.Context(), catalogLinux, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		regLinux.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "linux registry", err)
	for _, p := range regLinux.List(t.Context()) {
		if p.ID == "omlx" {
			t.Fatal("List must hide omlx on linux")
		}
	}
}
