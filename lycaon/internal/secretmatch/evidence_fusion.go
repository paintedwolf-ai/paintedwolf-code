package secretmatch

import "slices"

// fuseEvidence reads the original hits so a borrowed binding or a protection
// flag never becomes evidence for a second, unrelated overlap.
func fuseEvidence(hits []Match, check func() error) ([]Match, error) {
	var fused []Match
	for i, hit := range hits {
		var binding *Match
		needsBinding := hit.Source == SourceShapeRule && hit.VarName == "" && hit.Container == "" && hit.Reference == "" && !hit.Retired && !IsManagedRule(hit.RuleID)
		for j := range hits {
			if check != nil && j%1024 == 0 {
				if err := check(); err != nil {
					return nil, err
				}
			}
			other := &hits[j]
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
