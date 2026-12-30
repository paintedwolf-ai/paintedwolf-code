package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestGrantCategoryClosureUsesTypeAndRegistryIdentity(t *testing.T) {
	rule := invariantstest.Rule(t, enumclosure.Family, "approval-grant-categories-are-registered")
	for _, tc := range []struct {
		name, extra, rows string
		want              invariantstest.Outcome
	}{
		{"typed key and unrelated name", "", "", invariantstest.Passes},
		{"missing member", `const Extra ApprovalGrantCategory="extra"`, "", invariantstest.Violates},
		{"duplicate key", `const Extra ApprovalGrantCategory="visible"`, ",{Category:Extra}", invariantstest.Violates},
		{"duplicate membership", "", ",{Category:Visible}", invariantstest.Violates},
		{"literal only", "", `,{Category:"undeclared"}`, invariantstest.Violates},
		{"untyped key", `const Extra="extra"`, ",{Category:Extra}", invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/pkg/api/categories.go": `package api
type ApprovalGrantCategory string
const Public ApprovalGrantCategory="visible"`,
				"lycaon/internal/hitl/categories.go": `package hitl
type ApprovalGrantCategory string
const Visible ApprovalGrantCategory="visible"
const ApprovalGrantCategoryNote="unrelated"
type spec struct{Category ApprovalGrantCategory}
` + tc.extra + `
var approvalGrantCategoryRegistry=[]spec{{Category:Visible}` + tc.rows + "}",
			})
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, tc.want, 0)
			if tc.name == "missing member" {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/hitl/categories.go", 6, 7, invariants.ID{Call: "check", Finding: "violation", Key: "Extra"})
			}
		})
	}
}
