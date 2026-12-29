package enumclosure

import (
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const verificationDir = "internal/session/verification"

// verificationVocabularies are the wire types that a settlement or a progress
// decision records about verification.
func verificationVocabularies(r *invariants.Run) []string {
	scope := r.TypedPackage("pkg/api").Types.Scope()
	var out []string
	for _, name := range scope.Names() {
		object, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || !strings.HasPrefix(name, "Verification") {
			continue
		}
		if basic, ok := object.Type().Underlying().(*types.Basic); ok && basic.Kind() == types.String {
			out = append(out, name)
		}
	}
	r.Expect(len(out), "verification vocabularies")
	return out
}

// Every member of each verification vocabulary is handled by the summary, so
// a new member reaches the projection instead of being refused as unknown.
var verificationVocabularyRule = invariants.Invariant{
	Name:    "verification-summary-handles-every-vocabulary-member",
	Claim:   "The verification summary handles every value that a settlement or progress decision can record.",
	Anchors: []invariants.Anchor{invariants.Package(verificationDir)},
	Check: func(r *invariants.Run) {
		for _, typeName := range verificationVocabularies(r) {
			declared := consts(r, "pkg/api", func(c *types.Const) bool {
				named, ok := c.Type().(*types.Named)
				return ok && named.Obj().Name() == typeName
			})
			used := referenced(r, declared, verificationDir)
			for _, name := range sortedKeys(declared) {
				if !used[name] {
					r.ReportAt(declared[name].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "api.%s is never handled in %s; add it to the summary's vocabulary switches", name, verificationDir)
				}
			}
		}
	},
}
