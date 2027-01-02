package prompts

import (
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// evidenceMints is the mints template fact: whether the reader can hold a
// result of each evidence kind, from its tools or from the rows of a table that
// it can read, so copy names a handle only where one can be held.
func evidenceMints(held map[string]bool, readable []string) map[string]bool {
	minted, err := evidence.ActiveBinding().MintedKinds(held)
	if err != nil {
		return map[string]bool{}
	}
	for _, name := range readable {
		if rel, ok := recordrelations.Lookup(name); ok && rel.Evidence.Carried() {
			minted[rel.Evidence.Kind] = true
		}
	}
	return minted
}
