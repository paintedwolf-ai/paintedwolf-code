package website

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/llm"
	"gopkg.in/yaml.v3"
)

func TestMergeProvidersGroupsAndOrders(t *testing.T) {
	catalog := &llm.ProviderConfig{
		Providers: []llm.ProviderEntry{
			{ID: "zeta", Label: "Zeta", BaseURL: "https://zeta.example/v1", APIKeyEnv: "ZETA_KEY"},
			{ID: "compat", Kind: "openai-compatible", Label: "Compatible", BaseURL: "http://127.0.0.1:8080/v1"},
			{ID: "local", Label: "Local", BaseURL: "http://localhost:11434/v1"},
			{ID: "proxy", Label: "Proxy", BaseURL: "http://localhost:4000/v1", APIKeyEnv: "PROXY_KEY"},
			{ID: "ambient", Label: "Ambient", AmbientAuth: "google-adc"},
			{ID: "alpha", Label: "", BaseURL: "https://alpha.example/v1", APIKeyEnv: "ALPHA_KEY", Platforms: []string{"macos"}},
		},
	}
	overlay := &ProvidersOverlay{
		Groups: []Group{{ID: "local", Label: "Run locally"}, {ID: "cloud", Label: "Cloud"}},
		Providers: map[string]OverlayProvider{
			"zeta":    {KeyURL: "https://zeta.example/keys", WebsiteID: "zeta-site"},
			"compat":  {},
			"local":   {DownloadURL: "https://local.example"},
			"proxy":   {},
			"ambient": {},
			"alpha":   {Group: "cloud"},
		},
		ExtraProviders: []WebsiteProvider{{ID: "other", Name: "Other", Group: "custom", Custom: true}},
	}
	out, err := MergeProviders(catalog, overlay)
	if err != nil {
		t.Fatalf("MergeProviders: %v", err)
	}
	var got []string
	for _, p := range out.Providers {
		got = append(got, p.ID+":"+p.Group)
	}
	want := "local:local,proxy:local,alpha:cloud,ambient:cloud,zeta-site:cloud,compat:custom,other:custom"
	if strings.Join(got, ",") != want {
		t.Fatalf("providers = %s, want %s", strings.Join(got, ","), want)
	}
	byID := map[string]WebsiteProvider{}
	for _, p := range out.Providers {
		byID[p.ID] = p
	}
	if byID["alpha"].Name != "alpha" || len(byID["alpha"].Platforms) != 1 {
		t.Fatalf("alpha = %+v", byID["alpha"])
	}
	if !byID["zeta-site"].RequiresAPIKey || byID["ambient"].RequiresAPIKey || byID["ambient"].AmbientAuth != "google-adc" {
		t.Fatalf("auth shape: zeta %+v ambient %+v", byID["zeta-site"], byID["ambient"])
	}
}

func TestMergeProvidersRejectsInconsistentOverlays(t *testing.T) {
	entry := llm.ProviderEntry{ID: "keyed", Label: "Keyed", APIKeyEnv: "KEY"}
	ambient := llm.ProviderEntry{ID: "ambient", Label: "Ambient", AmbientAuth: "google-adc"}
	groups := []Group{{ID: "cloud", Label: "Cloud"}}
	cases := map[string]struct {
		catalog []llm.ProviderEntry
		overlay ProvidersOverlay
	}{
		"engine provider without overlay row": {
			catalog: []llm.ProviderEntry{entry},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{}},
		},
		"overlay row without engine provider": {
			catalog: []llm.ProviderEntry{entry},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{"keyed": {}, "absent": {}}},
		},
		"key link for a provider without a key field": {
			catalog: []llm.ProviderEntry{ambient},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{"ambient": {KeyURL: "https://x"}}},
		},
		"unknown group": {
			catalog: []llm.ProviderEntry{entry},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{"keyed": {Group: "other"}}},
		},
		"duplicate website id": {
			catalog: []llm.ProviderEntry{entry, ambient},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{"keyed": {}, "ambient": {WebsiteID: "keyed"}}},
		},
		"extra provider without id": {
			catalog: []llm.ProviderEntry{entry},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{"keyed": {}},
				ExtraProviders: []WebsiteProvider{{Group: "custom"}}},
		},
		"extra provider colliding with an engine provider": {
			catalog: []llm.ProviderEntry{entry},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{"keyed": {}},
				ExtraProviders: []WebsiteProvider{{ID: "keyed", Group: "custom"}}},
		},
		"extra provider with unknown group": {
			catalog: []llm.ProviderEntry{entry},
			overlay: ProvidersOverlay{Groups: groups, Providers: map[string]OverlayProvider{"keyed": {}},
				ExtraProviders: []WebsiteProvider{{ID: "other", Group: "other"}}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			overlay := tc.overlay
			if _, err := MergeProviders(&llm.ProviderConfig{Providers: tc.catalog}, &overlay); err == nil {
				t.Fatal("inconsistent overlay accepted")
			}
		})
	}
	if _, err := MergeProviders(nil, &ProvidersOverlay{}); err == nil {
		t.Fatal("nil catalog accepted")
	}
	if _, err := MergeProviders(&llm.ProviderConfig{}, nil); err == nil {
		t.Fatal("nil overlay accepted")
	}
}

func TestRenderProvidersYAMLProjectsTheBundledCatalog(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{config.Providers: `providers:
  - id: fireworks
    label: Fireworks
    base_url: https://api.fireworks.ai/inference/v1
    api_key_env: FIREWORKS_API_KEY
    models: []
`})
	dir := t.TempDir()
	overlayPath := filepath.Join(dir, "overlay.yaml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(overlayPath, []byte(body), 0o600); err != nil {
			t.Fatalf("write overlay: %v", err)
		}
	}
	write("groups:\n  - id: cloud\n    label: Cloud\nproviders:\n  fireworks:\n    key_url: https://fireworks.example/keys\n")
	body, err := RenderProvidersYAML(overlayPath)
	if err != nil {
		t.Fatalf("RenderProvidersYAML: %v", err)
	}
	if !strings.HasPrefix(string(body), generatedHeader) {
		t.Fatal("missing generated header")
	}
	var round WebsiteProviders
	if err := yaml.Unmarshal(body, &round); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if len(round.Providers) != 1 || round.Providers[0].ID != "fireworks" || !round.Providers[0].RequiresAPIKey {
		t.Fatalf("providers = %+v", round.Providers)
	}

	for name, body := range map[string]string{
		"no groups": "providers: {}\n",
		"malformed": "groups: [",
		"stale row": "groups:\n  - id: cloud\n    label: Cloud\nproviders:\n  fireworks: {}\n  absent: {}\n",
	} {
		write(body)
		if _, err := RenderProvidersYAML(overlayPath); err == nil {
			t.Errorf("%s: overlay accepted", name)
		}
	}
	if _, err := RenderProvidersYAML(filepath.Join(dir, "absent.yaml")); err == nil {
		t.Fatal("missing overlay accepted")
	}
}
