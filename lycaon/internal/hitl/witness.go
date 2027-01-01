package hitl

import (
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"sort"
	"strings"
)

// RootsDigest identifies the attached jail roots a grant witness pins.
func RootsDigest(roots []string) string {
	cp := make([]string, 0, len(roots))
	for _, root := range roots {
		if strings.TrimSpace(root) != "" {
			cp = append(cp, root)
		}
	}
	sort.Strings(cp)
	sum := sha256.Sum256([]byte(strings.Join(cp, "\x00")))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// BoundaryWitness is the jail a lease was reviewed under.
func BoundaryWitness(c Contained) ApprovalGrantWitness {
	return ApprovalGrantWitness{
		FSJailed:    c.FSJailed,
		Egress:      strings.TrimSpace(c.Egress),
		RootsDigest: RootsDigest(c.Roots),

		UnheldPathRules: append([]string(nil), c.UnheldPathRules...),
	}
}

// WitnessEqual reports whether two boundary witnesses describe the same jail.
func WitnessEqual(a, b ApprovalGrantWitness) bool {
	return sameJail(a, b) && slices.Equal(a.UnheldPathRules, b.UnheldPathRules)
}

// Covers reports whether an approval given for w holds in the jail now: it is
// the same one, and the card named every path rule that does not hold there.
func (w ApprovalGrantWitness) Covers(now ApprovalGrantWitness) bool {
	return sameJail(w, now) && w.NamesRules(now.UnheldPathRules)
}

// NamesRules reports whether the card named each of the path rules.
func (w ApprovalGrantWitness) NamesRules(rules []string) bool {
	return !slices.ContainsFunc(rules, func(rule string) bool { return !slices.Contains(w.UnheldPathRules, rule) })
}

func sameJail(a, b ApprovalGrantWitness) bool {
	return a.FSJailed == b.FSJailed && a.Egress == b.Egress && a.RootsDigest == b.RootsDigest
}
