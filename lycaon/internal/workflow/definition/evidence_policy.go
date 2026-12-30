package definition

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/vocabulary"
)

const evidenceLeafPrefix = "evidence_passed:"

func PhaseEvidenceRequirements(manifest Manifest, phaseID string) []string {
	phase, ok := manifest.PhaseByID(phaseID)
	if !ok {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(leaf string) {
		kind := LeafEvidenceRequirement(leaf)
		if kind == "" {
			return
		}
		if _, dup := seen[kind]; dup {
			return
		}
		seen[kind] = struct{}{}
		out = append(out, kind)
	}
	for _, gate := range phase.Gates {
		add(gate)
	}
	leaves, _ := CompletionLeaves(phase.CompleteWhen)
	for _, leaf := range leaves {
		add(leaf)
	}
	return out
}

// LeafEvidenceRequirement returns the normalized evidence gate type required
// by a single workflow gate leaf, or "" when the leaf is not an evidence gate.
func LeafEvidenceRequirement(leaf string) string {
	leaf = strings.TrimSpace(leaf)
	if ev := vocabulary.PropertiesOf(leaf).Evidence; ev != "" {
		leaf = evidenceLeafPrefix + string(ev)
	}
	if !strings.HasPrefix(leaf, evidenceLeafPrefix) {
		return ""
	}
	return string(evidence.RequirementGateType(evidence.GateType(strings.TrimSpace(strings.TrimPrefix(leaf, evidenceLeafPrefix)))))
}
