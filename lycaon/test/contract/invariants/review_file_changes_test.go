package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestReviewFileChangesCoverageInvariant(t *testing.T) {
	t.Parallel()

	rule := invariantstest.Rule(t, forbiddencalls.Family, "review-file-changes-callers-covered-by-refusal-table")
	clean := map[string]string{
		"lycaon/internal/tools/file_change_review.go":           "package tools\n\ntype ToolContext struct{}\n\nfunc (ToolContext) ReviewFileChanges() error { return nil }\n",
		"lycaon/internal/tools/native/producer.go":              "package native\n\nimport \"github.com/lycaon/lycaon/internal/tools\"\n\nfunc produce(tc tools.ToolContext) error { return tc.ReviewFileChanges() }\n",
		"lycaon/internal/toolhost/refused_file_changes_test.go": "package toolhost_test\n\nvar noChangesNothingReviewCallers = map[string]string{\n\t\"internal/tools/native/producer.go:produce\": \"native_producer\",\n}\n",
	}

	cases := []struct {
		name      string
		files     map[string]string
		want      invariantstest.Outcome
		wantCount int
	}{
		{
			name:  "clean",
			files: clean,
			want:  invariantstest.Passes,
		},
		{
			name: "missing_new_producer_fails",
			files: invariantstest.With(clean, map[string]string{
				"lycaon/internal/tools/native/new_producer.go": "package native\n\nimport \"github.com/lycaon/lycaon/internal/tools\"\n\nfunc newProducer(tc tools.ToolContext) error { return tc.ReviewFileChanges() }\n",
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
		{
			name: "stale_table_entry_fails",
			files: invariantstest.With(clean, map[string]string{
				"lycaon/internal/toolhost/refused_file_changes_test.go": "package toolhost_test\n\nvar noChangesNothingReviewCallers = map[string]string{\n\t\"internal/tools/native/producer.go:produce\": \"native_producer\",\n\t\"internal/tools/native/removed.go:gone\": \"removed\",\n}\n",
			}),
			want:      invariantstest.Violates,
			wantCount: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, tc.wantCount)
		})
	}
}
