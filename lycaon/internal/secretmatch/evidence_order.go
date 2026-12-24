package secretmatch

import (
	"cmp"
	"slices"
)

// compareBinding chooses a whole evidence record. A live managed reference
// and its binding must come from the same donor.
func compareBinding(a, b Match) int {
	return cmp.Or(
		preferredFlag(IsManagedRule(a.RuleID), IsManagedRule(b.RuleID)),
		preferredFlag(!a.Retired, !b.Retired),
		preferredFlag(a.NonDisclosable, b.NonDisclosable),
		preferredFlag(a.Reference != "", b.Reference != ""),
		cmp.Compare(a.Container, b.Container), cmp.Compare(a.VarName, b.VarName),
		cmp.Compare(a.Reference, b.Reference), cmp.Compare(a.Source, b.Source),
		cmp.Compare(a.Fingerprint, b.Fingerprint), cmp.Compare(a.Title, b.Title),
		cmp.Compare(a.Severity, b.Severity), cmp.Compare(a.GenericShape, b.GenericShape),
		preferredFlag(!a.vendor, !b.vendor),
	)
}

func preferredFlag(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return -1
	}
	return 1
}

// orderedMatches establishes the same traversal for overlap grouping and projection.
func orderedMatches(hits []Match) []Match {
	ordered := slices.Clone(hits)
	slices.SortFunc(ordered, func(a, b Match) int {
		if span := cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(b.End, a.End), cmp.Compare(a.RuleID, b.RuleID)); span != 0 {
			return span
		}
		return compareBinding(a, b)
	})
	return ordered
}

// dedupeOverlaps keeps the preferred match for each overlapping span. Hits
// arrive in detector map order; merging in span order makes the result
// independent of it.
func dedupeOverlaps(hits []Match) []Match {
	if len(hits) <= 1 {
		return hits
	}
	ordered := orderedMatches(hits)
	kept := make([]Match, 0, len(ordered))
	for _, h := range ordered {
		// In span order, a match apart from the last one kept is apart from all.
		last := len(kept) - 1
		if last < 0 || !overlaps(kept[last], h) {
			kept = append(kept, h)
			continue
		}
		protected := h.NonDisclosable || kept[last].NonDisclosable
		if prefer(h, kept[last]) {
			kept[last] = h
		}
		kept[last].NonDisclosable = protected
	}
	return kept
}

func overlaps(a, b Match) bool {
	return a.Start < b.End && b.Start < a.End
}

func covers(a, b Match) bool {
	return a.Start <= b.Start && b.End <= a.End
}

// prefer reports whether a should replace b as the name for a span both cover.
// A managed capability names every span it covers, and a live capability names
// bytes a retired version shares with it.
func prefer(a, b Match) bool {
	am, bm := IsManagedRule(a.RuleID), IsManagedRule(b.RuleID)
	if am != bm {
		if am && covers(a, b) {
			return true
		}
		if bm && covers(b, a) {
			return false
		}
	}
	if am && bm && a.Retired != b.Retired {
		if !a.Retired && covers(a, b) {
			return true
		}
		if !b.Retired && covers(b, a) {
			return false
		}
	}
	if a.vendor != b.vendor {
		return !a.vendor
	}
	ra, rb := SeverityRank(a.Severity), SeverityRank(b.Severity)
	if ra != rb {
		return ra > rb
	}
	la, lb := a.End-a.Start, b.End-b.Start
	if la != lb {
		return la > lb
	}
	if a.RuleID != b.RuleID {
		return a.RuleID < b.RuleID
	}
	return compareBinding(a, b) < 0
}
