package llm

import (
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestRegistryKeepsResolvedNamespacesAcrossConfigReload(t *testing.T) {
	source := []byte(`providers:
  - {id: inherited, kind: custom}
  - {id: disabled, kind: custom, model_id_namespace: none}
  - {id: assigned, kind: custom, model_id_namespace: vendor_slash}
`)
	var previous *Registry
	var original providerkind.ModelIDNamespace
	for _, generation := range []struct {
		vendors    string
		equivalent bool
	}{{"publisher., press.", true}, {"press., publisher.", true}, {"another.", false}} {
		vendors := generation.vendors
		configtest.Overlay(t, map[config.Rel]string{config.ProviderKinds: `kinds:
  custom:
    protocol: bedrock_converse
    picker_group: cloud
    model_id_namespace: bedrock_profile
    rate_id_prefixes: [region.]
    profile_vendor_prefixes: [` + vendors + `]
`})
		cfg, err := decodeProviderConfig(source)
		testutil.FailErr(t, "decodeProviderConfig failed", err)
		source, err = yaml.Marshal(cfg)
		testutil.FailErr(t, "yaml.Marshal failed", err)
		current, ok := providerkind.ParseModelIDNamespace("bedrock_profile")
		if !ok {
			t.Fatal("profile unavailable")
		}
		if previous == nil {
			original = current
		} else {
			if (current == original) != generation.equivalent {
				t.Fatalf("profile identity failed for %q", vendors)
			}
			if got, ok := previous.ProviderNamespace("inherited"); !ok || got != original {
				t.Fatal("published registry switched generations")
			}
		}
		rows := make(map[string]CatalogEntry)
		providers := make(map[string]modelcall.Provider)
		for _, provider := range cfg.Providers {
			if provider.ID == "inherited" && provider.ModelIDNamespaceOverride != "" {
				t.Fatal("inherited namespace serialized as an override")
			}
			entry, err := resolveLocalEntry(provider, nil)
			testutil.FailErr(t, "resolveLocalEntry failed", err)
			rows[provider.ID] = entry
			providers[provider.ID] = &captureProvider{id: provider.ID}
		}
		reg := newTestRegistry()
		reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{Providers: providers, Entries: rows}))
		for id, want := range map[string]providerkind.ModelIDNamespace{"inherited": current, "disabled": providerkind.ModelIDNamespaceNone, "assigned": providerkind.ModelIDNamespaceVendorSlash} {
			if got, ok := reg.ProviderNamespace(id); !ok || got != want {
				t.Fatalf("registry %s got %q known=%v, want %q", id, got, ok, want)
			}
		}
		previous = reg
	}
}
