package enumclosure

import (
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const verificationDir = "internal/session/verification"

// verificationVocabularies are the closed sets the verification summary reads
// from host-written settlements and progress decisions.
var verificationVocabularies = []string{
	"VerificationDecision",
	"VerificationRunDisposition",
	"VerificationExecutionState",
	"VerificationObservedVerdict",
	"VerificationCoverage",
}

// Every member of each verification vocabulary is handled by the summary, so
// a new member reaches the projection instead of being refused as unknown.
var verificationVocabularyRule = invariants.Invariant{
	Name:    "verification-summary-handles-every-vocabulary-member",
	Claim:   "The verification summary handles every value that a settlement or progress decision can record.",
	Anchors: verificationVocabularyAnchors(),
	Check: func(r *invariants.Run) {
		for _, typeName := range verificationVocabularies {
			declared := consts(r, "pkg/api", func(c *types.Const) bool {
				named, ok := c.Type().(*types.Named)
				return ok && named.Obj().Name() == typeName
			})
			used := referenced(r, declared, verificationDir)
			for _, name := range sortedKeys(declared) {
				if !used[name] {
					r.ReportAt(declared[name].Pos(), name, "api.%s is never handled in %s; add it to the summary's vocabulary switches", name, verificationDir)
				}
			}
		}
	},
}

func verificationVocabularyAnchors() []invariants.Anchor {
	anchors := []invariants.Anchor{invariants.Package(verificationDir)}
	for _, typeName := range verificationVocabularies {
		anchors = append(anchors, invariants.Decl("pkg/api", typeName))
	}
	return anchors
}
