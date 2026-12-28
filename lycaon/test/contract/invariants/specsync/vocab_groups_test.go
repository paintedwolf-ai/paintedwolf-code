package specsync

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestVocabMemberKeyIsInjectiveForEmptyAndLookalikes(t *testing.T) {
	t.Parallel()

	corpus := invariantstest.Fixture(t, map[string]string{
		"docs/openapi/vocab/Sample.yaml":   "name: Sample\n",
		"lycaon/internal/sample/sample.go": "package sample\n\nconst Empty = \"\"\n",
	})

	runCheck := func(yamlMembers, goMembers []string) invariants.Result {
		yamlKeys := make([]string, len(yamlMembers))
		for i, v := range yamlMembers {
			yamlKeys[i] = vocabMemberKey(v)
		}
		goKeys := make([]string, len(goMembers))
		for i, v := range goMembers {
			goKeys[i] = vocabMemberKey(v)
		}
		return invariants.Evaluate(corpus, invariants.Invariant{
			Name:    "vocab-member-key-injective",
			Claim:   "Empty, whitespace, and literal lookalike vocabulary members remain distinct.",
			Anchors: []invariants.Anchor{invariants.File("docs/openapi/vocab/Sample.yaml")},
			Check: func(r *invariants.Run) {
				r.ExactCoverage("sample_group_members",
					invariants.Side{Name: "YAML", Items: inputItems("docs/openapi/vocab/Sample.yaml", yamlKeys)},
					invariants.Side{Name: "Go", Items: inputItems("lycaon/internal/sample/sample.go", goKeys)},
				)
			},
		})
	}

	invariantstest.Expect(t, runCheck([]string{"", "shelved"}, []string{"", "shelved"}), invariantstest.Passes, 0)
	invariantstest.Expect(t, runCheck([]string{""}, []string{" "}), invariantstest.Violates, 2)
	invariantstest.Expect(t, runCheck([]string{""}, []string{"<empty>"}), invariantstest.Violates, 2)
}
