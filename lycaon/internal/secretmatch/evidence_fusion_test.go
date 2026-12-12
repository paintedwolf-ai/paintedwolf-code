package secretmatch

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every subset of these evidence lenses has a known preferred binding.
// The preferred name and its reference deliberately have opposite lexical orders.
func TestBindingProvenanceSurvivesEvidencePermutations(t *testing.T) {
	t.Parallel()
	const body = "0123456789"
	shape := Match{Start: 1, End: 9, RuleID: "catalog", Title: "catalog", Source: SourceShapeRule, Severity: "critical"}
	live := Match{Start: 2, End: 8, RuleID: ManagedRuleID, Title: ManagedRuleTitle, Source: SourceRememberedMatch,
		Container: "store", VarName: "a", Reference: "ref-z", Fingerprint: "live-a", NonDisclosable: true}
	alias := live
	alias.VarName, alias.Reference, alias.Fingerprint = "z", "ref-a", "live-z"
	retired := live
	retired.VarName, retired.Fingerprint, retired.Retired = "old", "retired", true
	partial := live
	partial.VarName, partial.Reference, partial.Fingerprint = "fragment", "", "partial"
	harvest := Match{Start: 2, End: 8, RuleID: HarvestRuleID, Title: "container", Source: SourceContainerHarvest,
		Container: "a", VarName: "z", Fingerprint: "harvest-a"}
	other := harvest
	other.Container, other.VarName, other.Fingerprint = "z", "a", "harvest-z"
	donors := []Match{live, alias, partial, retired, harvest, other}
	for mask := 1; mask < 1<<len(donors); mask++ {
		var exact []Match
		for i, donor := range donors {
			if mask&(1<<i) != 0 {
				exact = append(exact, donor)
			}
		}
		preferred := exact[0]
		if preferred.Retired {
			preferred.Reference = ""
		}
		for _, perm := range hitPermutations(exact) {
			fused, err := fuseEvidence(perm, nil)
			testutil.FailErr(t, "fuse exact bindings", err)
			if got := DedupeAndSort(fused); !slices.Equal(got, []Match{preferred}) {
				t.Fatalf("dedupe chose another binding: got %+v, want %+v", got, preferred)
			}
		}
		raw := append(slices.Clone(exact), shape)
		for _, perm := range hitPermutations(raw) {
			fused, err := fuseEvidence(perm, t.Context().Err)
			testutil.FailErr(t, "fuse evidence", err)
			for i, got := range fused {
				want := perm[i]
				want.NonDisclosable = preferred.NonDisclosable
				if want.Source == SourceShapeRule {
					want.VarName, want.Container, want.Reference, want.Retired = preferred.VarName, preferred.Container, preferred.Reference, preferred.Retired
				}
				if want.Retired {
					want.Reference = ""
				}
				if got != want {
					t.Fatalf("fusion changed evidence identity: got %+v, want %+v", got, want)
				}
			}
			assertBindingProjection(t, body, fused, preferred)
		}
	}
}

func assertBindingProjection(t *testing.T, body string, fused []Match, preferred Match) {
	t.Helper()
	got, markers := rewriteMatches(body, fused, true)
	want := "0" + RedactedMarker + "9"
	if preferred.Reference != "" {
		want = "0" + RedactedMarker + preferred.Reference + RedactedMarker + "9"
		if markers[1].Fingerprint != preferred.Fingerprint || markers[1].Reference != preferred.Reference {
			t.Fatalf("reference attribution = %+v, want %+v", markers[1], preferred)
		}
	}
	if got != want {
		t.Fatalf("projection = %q, want %q for %+v", got, want, fused)
	}
}

// Only original protected intervals can lend protection or provenance.
func TestEvidenceFusionUsesOriginalOverlaps(t *testing.T) {
	t.Parallel()
	raw := []Match{
		{Start: 0, End: 4, RuleID: ManagedRuleID, VarName: "key", Source: SourceRememberedMatch, NonDisclosable: true, Reference: "ref"},
		{Start: 2, End: 6, RuleID: "catalog-middle", Source: SourceShapeRule, Severity: "high"},
		{Start: 4, End: 8, RuleID: "catalog-end", Source: SourceShapeRule, Severity: "critical"},
	}
	for _, perm := range hitPermutations(raw) {
		fused, err := fuseEvidence(perm, nil)
		testutil.FailErr(t, "fuse overlapping evidence", err)
		for _, hit := range fused {
			direct := overlaps(hit, raw[0])
			if hit.NonDisclosable != direct || (hit.Reference == raw[0].Reference) != direct {
				t.Fatalf("original managed span = %+v, inconsistent disclosure on %+v", raw[0], hit)
			}
		}
		winner := raw[2]
		winner.NonDisclosable = true
		if got := DedupeAndSort(fused); !slices.Equal(got, []Match{winner}) {
			t.Fatalf("overlap grouping lost protection or lent a binding to the final span: %+v", got)
		}
	}
}

func TestInterruptedFusionReturnsNoPartialEvidence(t *testing.T) {
	t.Parallel()
	hits := []Match{{Start: 0, End: 9, Source: SourceShapeRule}, {Start: 2, End: 8, RuleID: ManagedRuleID, NonDisclosable: true}}
	original := slices.Clone(hits)
	checks := 0
	fused, err := fuseEvidence(hits, func() error {
		checks++
		if checks == 2 {
			return context.Canceled
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || fused != nil || !slices.Equal(hits, original) {
		t.Fatalf("interrupted fusion returned %+v, %v; original evidence %+v", fused, err, hits)
	}
}
