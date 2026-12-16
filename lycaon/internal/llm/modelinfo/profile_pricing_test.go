package modelinfo

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/pricing"
)

func TestProfileRulesAndRatesFollowDeclaredSegments(t *testing.T) {
	catalog, err := providerkind.Load()
	if err != nil {
		t.Fatal(err)
	}
	var priced, resolutionOnly int
	const model = "model-family.2:0"
	for _, name := range catalog.Names() {
		kind, _ := catalog.Lookup(name)
		ns := kind.ModelIDNamespace
		if ns != providerkind.ModelIDNamespaceBedrockProfile {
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
