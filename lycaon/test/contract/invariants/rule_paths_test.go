package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestRulePathsLexicalShadowingBeforeInnerDecl(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, closure.Family, "rules-name-paths-that-exist")
	rule.Exempt = nil
	corpus := invariantstest.Fixture(t, map[string]string{
		"lycaon/internal/present.go":     "package internal\n",
		"lycaon/other/missing_before.go": "package other\n",
		"lycaon/test/contract/invariants/sample/rule.go": `package sample
const base = "internal/"
func check() {
	_ = base + "missing_before.go"
	const base = "other/"
	_ = base + "missing_before.go"
}
`,
	})
	result := invariants.Evaluate(corpus, rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/test/contract/invariants/sample/rule.go", 4, 6, invariants.ID{Call: "check", Finding: "violation", Key: "internal/missing_before.go"})
}

func TestRulePathsLegalSelfShadowingTerminates(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, closure.Family, "rules-name-paths-that-exist")
	rule.Exempt = nil
	corpus := invariantstest.Fixture(t, map[string]string{
		"lycaon/internal/present.go":      "package internal\n",
		"lycaon/internal/kept/present.go": "package kept\n",
		"lycaon/test/contract/invariants/sample/rule.go": `package sample
const base = "internal/"
func check() {
	_ = base + "present.go"
	const base = base + "kept/"
	_ = base + "missing_after.go"
}
`,
	})
	result := invariants.Evaluate(corpus, rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/test/contract/invariants/sample/rule.go", 6, 6, invariants.ID{Call: "check", Finding: "violation", Key: "internal/kept/missing_after.go"})
}
