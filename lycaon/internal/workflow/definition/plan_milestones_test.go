package definition

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A plan milestone declaration and the host completion predicates must agree
// in both directions, its copy may name only host values, and its skip phases
// must be phases of the workflow.
func TestPlanMilestoneDeclarationsAreRefusedWhenTheyDrift(t *testing.T) {
	registry, err := RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	var shipped Manifest
	for _, m := range registry.List() {
		if len(m.PlanMilestones) > 0 && !m.Retired {
			shipped = m
			break
		}
	}
	if len(shipped.PlanMilestones) == 0 {
		t.Fatal("no shipped workflow declares plan milestones")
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
			m := cloneManifest(shipped)
			m.PlanMilestones = tc.mutate(slices.Clone(m.PlanMilestones))
			raw, err := MarshalManifestYAML(m)
			testutil.FailErr(t, "MarshalManifestYAML", err)
			err = loadPlanMilestoneManifest([]byte(raw))
			if tc.valid && err != nil {
				t.Fatalf("declaration refused: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("drifted declaration loaded")
			}
		})
	}
}

func loadPlanMilestoneManifest(raw []byte) error {
	m, err := ParseManifestYAML(raw)
	if err != nil {
		return err
	}
	return ValidatePhaseTargets(m)
}
