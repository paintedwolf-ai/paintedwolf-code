package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestApprovalSubjectKindsClosureFailsClosed(t *testing.T) {
	t.Parallel()
	const file = "lycaon/pkg/api/checkpoint_types.go"
	src := func(fnName, body string) map[string]string {
		return map[string]string{
			file: "package api\n\ntype ApprovalSubjectKind string\n\nconst (\n" +
				"\tApprovalSubjectKindAction ApprovalSubjectKind = \"action\"\n" +
				"\tApprovalSubjectKindSecret ApprovalSubjectKind = \"secret\"\n" +
				")\n\nfunc " + fnName + "() []ApprovalSubjectKind {\n\treturn []ApprovalSubjectKind{" + body + "}\n}\n",
		}
	}
	rule := invariantstest.Rule(t, enumclosure.Family, "approval-subject-kinds-are-listed")
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
	}{
		"valid control":  {files: src("AllApprovalSubjectKinds", "ApprovalSubjectKindAction, ApprovalSubjectKindSecret"), want: invariantstest.Passes},
		"omission":       {files: src("AllApprovalSubjectKinds", "ApprovalSubjectKindAction"), want: invariantstest.Violates},
		"repetition":     {files: src("AllApprovalSubjectKinds", "ApprovalSubjectKindAction, ApprovalSubjectKindSecret, ApprovalSubjectKindAction"), want: invariantstest.Violates},
		"empty result":   {files: src("AllApprovalSubjectKinds", ""), want: invariantstest.Fails},
		"renamed anchor": {files: src("ListedApprovalSubjectKinds", "ApprovalSubjectKindAction, ApprovalSubjectKindSecret"), want: invariantstest.MissesAnchor},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, 0)
		})
	}
}
