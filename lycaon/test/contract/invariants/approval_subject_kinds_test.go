package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestApprovalSubjectKindsClosureFailsClosed(t *testing.T) {
	t.Parallel()
	const relFile = "pkg/api/checkpoint_types.go"
	const file = "lycaon/" + relFile
	srcWithFnBody := func(fnName, fnBody string) map[string]string {
		return map[string]string{
			file: "package api\n\ntype ApprovalSubjectKind string\n\nconst (\n" +
				"\tApprovalSubjectKindAction ApprovalSubjectKind = \"action\"\n" +
				"\tApprovalSubjectKindSecret ApprovalSubjectKind = \"secret\"\n" +
				")\n\nfunc " + fnName + "() []ApprovalSubjectKind {\n" + fnBody + "\n}\n",
		}
	}
	src := func(fnName, elts string) map[string]string {
		return srcWithFnBody(fnName, "\treturn []ApprovalSubjectKind{"+elts+"}")
	}

	rule := invariantstest.Rule(t, enumclosure.Family, "approval-subject-kinds-are-listed")
	for name, tc := range map[string]struct {
		files     map[string]string
		want      invariantstest.Outcome
		wantCount int
		siteLine  int
		siteCol   int
		siteID    string
		siteKey   string
		wantKey   string
	}{
		"valid control": {
			files: src("AllApprovalSubjectKinds", "ApprovalSubjectKindAction, ApprovalSubjectKindSecret"),
			want:  invariantstest.Passes,
		},
		"omission": {
			files:     src("AllApprovalSubjectKinds", "ApprovalSubjectKindAction"),
			want:      invariantstest.Violates,
			wantCount: 1,
			siteLine:  7,
			siteCol:   2,
			siteID:    "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
			siteKey:   "ApprovalSubjectKindSecret",
			wantKey:   "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
		},
		"repetition": {
			files:     src("AllApprovalSubjectKinds", "ApprovalSubjectKindAction, ApprovalSubjectKindSecret, ApprovalSubjectKindAction"),
			want:      invariantstest.Violates,
			wantCount: 1,
			siteLine:  11,
			siteCol:   85,
			siteID:    "approval-subject-kinds-duplicate:ApprovalSubjectKindAction",
			siteKey:   "ApprovalSubjectKindAction",
			wantKey:   "approval-subject-kinds-duplicate:ApprovalSubjectKindAction",
		},
		"discarded literal does not satisfy coverage": {
			files: srcWithFnBody(
				"AllApprovalSubjectKinds",
				"\t_ = []ApprovalSubjectKind{ApprovalSubjectKindAction, ApprovalSubjectKindSecret}\n\treturn []ApprovalSubjectKind{ApprovalSubjectKindAction}",
			),
			want:      invariantstest.Violates,
			wantCount: 1,
			siteLine:  7,
			siteCol:   2,
			siteID:    "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
			siteKey:   "ApprovalSubjectKindSecret",
			wantKey:   "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
		},
		"local shadow with same spelling": {
			files: srcWithFnBody(
				"AllApprovalSubjectKinds",
				"\tconst ApprovalSubjectKindSecret ApprovalSubjectKind = \"secret\"\n\treturn []ApprovalSubjectKind{ApprovalSubjectKindAction, ApprovalSubjectKindSecret}",
			),
			want:      invariantstest.Violates,
			wantCount: 2,
			siteLine:  7,
			siteCol:   2,
			siteID:    "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
			siteKey:   "ApprovalSubjectKindSecret",
			wantKey:   "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
		},
		"selector with same spelling": {
			files: srcWithFnBody(
				"AllApprovalSubjectKinds",
				"\tother := struct{ ApprovalSubjectKindSecret ApprovalSubjectKind }{ApprovalSubjectKindSecret: \"secret\"}\n\treturn []ApprovalSubjectKind{ApprovalSubjectKindAction, other.ApprovalSubjectKindSecret}",
			),
			want:      invariantstest.Violates,
			wantCount: 2,
			siteLine:  7,
			siteCol:   2,
			siteID:    "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
			siteKey:   "ApprovalSubjectKindSecret",
			wantKey:   "approval-subject-kinds-missing:ApprovalSubjectKindSecret",
		},
		"unsupported return shape": {
			files: srcWithFnBody(
				"AllApprovalSubjectKinds",
				"\tvar kinds []ApprovalSubjectKind\n\treturn kinds",
			),
			want:      invariantstest.Violates,
			wantCount: 1,
			siteLine:  12,
			siteCol:   9,
			siteID:    "approval-subject-kinds-not-composite",
			siteKey:   "slice literal",
			wantKey:   "approval-subject-kinds-not-composite",
		},
		"empty result": {
			files: src("AllApprovalSubjectKinds", ""),
			want:  invariantstest.Fails,
		},
		"renamed anchor": {
			files: src("ListedApprovalSubjectKinds", "ApprovalSubjectKindAction, ApprovalSubjectKindSecret"),
			want:  invariantstest.MissesAnchor,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, result, tc.want, tc.wantCount)
			if tc.siteLine > 0 {
				invariantstest.ExpectSite(t, result.Violations, file, tc.siteLine, tc.siteCol, invariants.ID{Call: "check", Finding: "violation", Key: tc.siteID})
				matched := false
				for _, v := range result.Violations {
					if v.Line == tc.siteLine && strings.Contains(v.Message, tc.siteKey) {
						matched = true
						break
					}
				}
				if !matched {
					t.Fatalf("no violation on line %d mentioning %q in %+v", tc.siteLine, tc.siteKey, result.Violations)
				}
			}
		})
	}
}
