package evidence

import (
	"slices"
	"strings"
)

func mergePathFidelity(current, incoming string) string {
	if fidelityRank(current) >= fidelityRank(incoming) {
		return current
	}
	return incoming
}

// fidelityTiers lists the declared trust tiers from most to least trusted.
// Rank and validity derive from this order.
var fidelityTiers = []string{FidelityStructured, FidelityScraped, FidelityOpaque}

// fidelityRank is 0 for an empty or undeclared tier, below every declared one.
func fidelityRank(tier string) int {
	if i := slices.Index(fidelityTiers, tier); i >= 0 {
		return len(fidelityTiers) - i
	}
	return 0
}

// RecordFidelity returns the effective trust tier for a ledger record.
func RecordFidelity(rec Record, ledger Ledger) string {
	if t := strings.TrimSpace(rec.Fidelity); t != "" {
		return t
	}
	if t := pathTrustForHandle(ledger, rec); t != "" {
		return t
	}
	return FidelityForShape(RecordShape(rec))
}

func pathTrustForHandle(ledger Ledger, rec Record) string {
	if len(ledger.PathFidelity) == 0 {
		return ""
	}
	best := ""
	for _, path := range IndexedPathsForRecord(rec) {
		if t, ok := ledger.PathFidelity[path]; ok {
			best = mergePathFidelity(best, t)
		}
	}
	return best
}

// FidelityForShape returns the default capture tier for a shape.
func FidelityForShape(shape string) string {
	switch strings.TrimSpace(shape) {
	case ShapeFileRegion, ShapeArtifact, ShapeVisual, ShapePageGeometry, ShapeStructuredEvent:
		return FidelityStructured
	case ShapeURL, ShapeSurfaceSnapshot:
		return FidelityScraped
	case ShapeCommand, ShapeOpaque:
		return FidelityOpaque
	default:
		return FidelityOpaque
	}
}
