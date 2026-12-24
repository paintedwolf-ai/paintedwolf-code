package definition

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A plan milestone declaration and the host completion predicates must agree
// in both directions, its copy may name only host values, and its skip phases
// must be phases of every catalogued version of its workflow.
func TestPlanMilestoneDeclarationsAreRefusedWhenTheyDrift(t *testing.T) {
	registry, err := RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	var versions []Manifest
	var shipped guidance.PlanMilestones
	for _, m := range registry.All() {
		declared, err := guidance.PlanMilestonesFor(m.ID)
		testutil.FailErr(t, "PlanMilestonesFor", err)
		if len(declared) > 0 {
			versions = append(versions, m)
			shipped = declared
		}
	}
	if len(versions) < 2 {
		t.Fatalf("declared workflows cover %d catalogued versions, want a sealed and a current one", len(versions))
	}
	cases := []struct {
		name   string
		mutate func(guidance.PlanMilestones) guidance.PlanMilestones
		valid  bool
	}{
		{"shipped declaration", func(d guidance.PlanMilestones) guidance.PlanMilestones { return d }, true},
		{"predicate without milestone", func(d guidance.PlanMilestones) guidance.PlanMilestones { return d[1:] }, false},
		{"milestone without predicate", func(d guidance.PlanMilestones) guidance.PlanMilestones {
			return append(d, guidance.PlanMilestone{ID: "undeclared", Label: "Undeclared", Next: "next"})
		}, false},
		{"duplicate milestone", func(d guidance.PlanMilestones) guidance.PlanMilestones { return append(d, d[0]) }, false},
		{"copy names unknown value", func(d guidance.PlanMilestones) guidance.PlanMilestones {
			d[0].Next = "{{ not_a_host_value }}"
			return d
		}, false},
		{"skip phase outside the workflow", func(d guidance.PlanMilestones) guidance.PlanMilestones {
			d[0].SkippedBy = "no-such-phase"
			return d
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			declared := tc.mutate(slices.Clone(shipped))
			for _, m := range versions {
				err := guidance.ValidatePlanMilestones(declared)
				if err == nil {
					err = checkPlanMilestoneSkips(m, declared)
				}
				if tc.valid && err != nil {
					t.Fatalf("%s@%s refused the declaration: %v", m.ID, m.Version, err)
				}
				if !tc.valid && err == nil {
					t.Fatalf("%s@%s accepted a drifted declaration", m.ID, m.Version)
				}
			}
		})
	}
}

// A bundled or sealed version whose own extends chain is shipped must define
// every declared skip phase; a chain with a non-shipped link is not held to it.
func TestShippedPlanMilestoneSkipsBindOnlyShippedChains(t *testing.T) {
	parentKey, childKey := ManifestKey("plan", "9.0.0"), ManifestKey("plan", "9.1.0")
	entries := map[string]Manifest{
		parentKey: {ID: "plan", Version: "9.0.0", PhaseDefs: []PhaseDef{{ID: "custom", Terminal: true}}},
		childKey:  {ID: "plan", Version: "9.1.0", Extends: parentKey},
	}
	for _, tc := range []struct {
		name          string
		parent, child ManifestSourceOrigin
		refused       bool
	}{
		{"bundled chain", OriginBundled, OriginBundled, true},
		{"sealed parent of a bundled child", OriginArchive, OriginBundled, true},
		{"installed pack chain", OriginDisk, OriginDisk, false},
		{"bundled child of an installed parent", OriginDisk, OriginBundled, false},
		{"overlay chain", OriginOverlay, OriginOverlay, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := map[string]ManifestSource{
				parentKey: {Key: parentKey, Origin: tc.parent},
				childKey:  {Key: childKey, Origin: tc.child},
			}
			err := validateShippedPlanMilestones(entries, sources)
			if tc.refused != (err != nil) {
				t.Fatalf("refused = %v, want %v", err, tc.refused)
			}
		})
	}
}
