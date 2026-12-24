package secretmatch

import (
	"context"
	"slices"
)

// BlankBytes masks bytes in place and keeps line breaks, so no line and no
// byte range beside them moves.
func BlankBytes(covered []byte) {
	for i, b := range covered {
		if b != '\n' && b != '\r' {
			covered[i] = '*'
		}
	}
}

// Evidence names the values a screen under ctx looks for, and the public
// values it passes over, by their device-keyed fingerprints.
func (m *Matcher) Evidence(ctx context.Context) (known, ignored []SecretFingerprint) {
	for _, value := range collectHarvestValues(ctx, m) {
		known = append(known, value.Fingerprint)
	}
	if m.ignoredSource != nil {
		for fingerprint, active := range m.ignoredSource(ctx) {
			if active {
				ignored = append(ignored, fingerprint)
			}
		}
	}
	slices.Sort(known)
	slices.Sort(ignored)
	return slices.Compact(known), ignored
}
