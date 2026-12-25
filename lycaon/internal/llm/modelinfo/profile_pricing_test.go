package modelinfo

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProfileRulesAndRatesFollowDeclaredSegments(t *testing.T) {
	catalog, err := providerkind.Load()
	testutil.FailErr(t, "providerkind.Load failed", err)
	var priced, resolutionOnly int
	const model = "model-family.2:0"
	for _, name := range catalog.Names() {
		kind, _ := catalog.Lookup(name)
		ns := kind.ModelIDNamespace
		if !ns.IsBedrockProfile() {
			continue
		}
		for _, vendor := range kind.ProfileVendorPrefixes {
			published := vendor + model
			if got := NamespaceLookupCandidatesFor(ns, published); !slices.Equal(got, []string{published, model}) {
				t.Fatalf("publisher candidates for %s: %v", published, got)
			}
			for _, region := range slices.Concat(kind.RateIDPrefixes, kind.ProfileResolutionPrefixes) {
				id := region + published
				raw := " " + strings.ToUpper(id) + " "
				if got := NamespaceLookupCandidatesFor(ns, raw); !slices.Equal(got, []string{id, published, model}) {
					t.Fatalf("profile candidates for %s: %v", id, got)
				}
				if got := NamespaceLookupCandidatesFor(providerkind.ModelIDNamespaceNone, raw); !slices.Equal(got, []string{id}) {
					t.Fatalf("unscoped model %s was stripped: %v", id, got)
				}
				want := id
				if slices.Contains(kind.RateIDPrefixes, region) {
					priced++
					want = published
				} else {
					resolutionOnly++
				}
				if got := pricing.NormalizeRateModelID(name, raw); got != want {
					t.Fatalf("rate lookup for %s: %s, want %s", id, got, want)
				}
			}
		}
	}
	if priced == 0 || resolutionOnly == 0 {
		t.Fatalf("profile boundaries: %d priced, %d resolution only", priced, resolutionOnly)
	}
}

func TestProfileNamespacePinnedAcrossCatalogGenerations(t *testing.T) {
	const profile = "bedrock_profile"
	generations := map[string][]*CatalogSnapshot{}
	for _, vendor := range []string{"first", "second"} {
		configtest.Overlay(t, map[config.Rel]string{config.ProviderKinds: `kinds:
  custom:
    protocol: bedrock_converse
    picker_group: cloud
    model_id_namespace: bedrock_profile
    rate_id_prefixes: [priced.]
    profile_vendor_prefixes: [` + vendor + `.]
`})
		ns, ok := providerkind.ParseModelIDNamespace(profile)
		if !ok {
			t.Fatal("explicit override unavailable")
		}
		rules := []ThinkingRule{{Models: []string{"family.1"}}}
		for _, namespaces := range [][]providerkind.ModelIDNamespace{nil, {ns}} {
			generations[vendor] = append(generations[vendor], NewCatalogSnapshot(namespaces, rules, nil))
		}
	}
	configtest.Overlay(t, map[config.Rel]string{config.ProviderKinds: "kinds: {}"})
	if _, ok := providerkind.ParseModelIDNamespace(profile); ok {
		t.Fatal("bound a new profile to an invalid catalog")
	}
	for owner, snapshots := range generations {
		for _, snapshot := range snapshots {
			for vendor := range generations {
				id := "priced." + vendor + ".family.1"
				if _, ok := snapshot.MatchThinkingRule(id); ok != (owner == vendor) {
					t.Fatalf("snapshot %s: lookup %q matched %v", owner, id, ok)
				}
			}
		}
	}
}

func TestProfileExactRulePrecedenceOverShippedSegments(t *testing.T) {
	catalog, err := providerkind.Load()
	testutil.FailErr(t, "providerkind.Load failed", err)
	type rule struct{ name, model string }
	spec := func(r rule) (ModelIDRuleSpec, bool) { return ModelIDRuleSpec{Models: []string{r.model}}, true }
	match := func(ns providerkind.ModelIDNamespace, probe string, rules ...rule) string {
		got, ok := MatchModelRuleFor(ns, probe, rules, spec)
		if !ok {
			return ""
		}
		return got.name
	}
	const model = "model-family.2:0"
	bare := rule{"bare", model}
	var checked int
	for _, name := range catalog.Names() {
		kind, _ := catalog.Lookup(name)
		ns := kind.ModelIDNamespace
		if !ns.IsBedrockProfile() {
			continue
		}
		regions := slices.Concat(kind.RateIDPrefixes, kind.ProfileResolutionPrefixes)
		for _, vendor := range kind.ProfileVendorPrefixes {
			publisher := rule{"publisher", vendor + model}
			for _, region := range regions {
				id := region + vendor + model
				raw := rule{"raw", id}
				probe := " " + strings.ToUpper(id) + " "
				for _, order := range [][]rule{{raw, publisher, bare}, {raw, bare, publisher}, {publisher, raw, bare}, {publisher, bare, raw}, {bare, raw, publisher}, {bare, publisher, raw}} {
					if got := match(ns, probe, order...); got != "raw" {
						t.Fatalf("%s with %v selected %q", id, order, got)
					}
				}
				for _, order := range [][]rule{{publisher, bare}, {bare, publisher}} {
					if got := match(ns, probe, order...); got != "publisher" {
						t.Fatalf("%s with %v selected %q", id, order, got)
					}
				}
				if got := match(ns, probe, bare); got != "bare" {
					t.Fatalf("%s bare fallback selected %q", id, got)
				}
				for _, other := range regions {
					if other != region && match(ns, other+vendor+model, raw) != "" {
						t.Fatalf("raw rule %s matched region %s", id, other)
					}
				}
				for _, scoped := range []string{vendor + model, model} {
					if got := match(ns, scoped, raw); got != "" {
						t.Fatalf("raw rule %s matched %s", id, scoped)
					}
				}
				if got := match(ns, region+"undeclared."+model, bare); got != "" {
					t.Fatalf("undeclared publisher under %s reached the bare rule", region)
				}
				for _, foreign := range []providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceNone, providerkind.ModelIDNamespaceVendorSlash} {
					if got := match(foreign, probe, publisher, bare); got != "" {
						t.Fatalf("namespace %q stripped %s to %q", foreign, id, got)
					}
					if got := match(foreign, probe, bare, publisher, raw); got != "raw" {
						t.Fatalf("namespace %q lost the raw rule for %s: %q", foreign, id, got)
					}
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Fatal("no shipped bedrock_profile segments")
	}
}
