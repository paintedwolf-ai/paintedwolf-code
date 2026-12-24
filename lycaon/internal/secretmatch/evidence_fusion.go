package secretmatch

import (
	"cmp"
	"slices"
	"sort"
)

// fuseEvidence reads the original hits so a borrowed binding or a protection
// flag never becomes evidence for a second, unrelated overlap.
func fuseEvidence(hits []Match, check func() error) ([]Match, error) {
	byStart := make([]*Match, len(hits))
	for i := range hits {
		byStart[i] = &hits[i]
	}
	slices.SortFunc(byStart, func(a, b *Match) int { return cmp.Compare(a.Start, b.Start) })
	// reach is the furthest end among a match and those that start before it.
	reach := make([]int, len(hits))
	for i, hit := range byStart {
		reach[i] = hit.End
		if i > 0 {
			reach[i] = max(reach[i], reach[i-1])
		}
	}
	var fused []Match
	for i, hit := range hits {
		if check != nil {
			if err := check(); err != nil {
				return nil, err
			}
		}
		var binding *Match
		needsBinding := hit.Source == SourceShapeRule && hit.VarName == "" && hit.Container == "" && hit.Reference == "" && !hit.Retired && !IsManagedRule(hit.RuleID)
		before := sort.Search(len(byStart), func(at int) bool { return byStart[at].Start >= hit.End })
		for at := before - 1; at >= 0 && reach[at] > hit.Start; at-- {
			other := byStart[at]
			if !overlaps(hit, *other) {
				continue
			}
			hit.NonDisclosable = hit.NonDisclosable || other.NonDisclosable
			if needsBinding && (other.Source == SourceContainerHarvest || IsManagedRule(other.RuleID)) {
				if binding == nil || compareBinding(*other, *binding) < 0 {
					binding = other
				}
			}
		}
		if binding != nil {
			hit.VarName = binding.VarName
			hit.Container = binding.Container
			hit.Reference = binding.Reference
			hit.Retired = binding.Retired
		}
		if hit.Retired {
			hit.Reference = ""
		}
		if hit != hits[i] {
			if fused == nil {
				fused = slices.Clone(hits)
			}
			fused[i] = hit
		}
	}
	if fused == nil {
		return hits, nil
	}
	return fused, nil
}
