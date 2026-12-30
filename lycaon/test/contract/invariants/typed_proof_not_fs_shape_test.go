package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

var typedProofTree = map[string]string{
	"lycaon/internal/session/workercompletion/worker_artifact.go": "package workercompletion\n\nfunc Prove() bool { return true }\n",
	"lycaon/internal/session/closeoutassembly/closeout.go":        "package closeoutassembly\n\nfunc Assemble() {}\n",
	"lycaon/internal/workflow/gates/gates.go":                     "package gates\n\nfunc Evaluate() bool { return true }\n",
}

func TestCompletionProofReadsNoDirectory(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "completion-and-gates-never-read-dir-as-proof")

	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {
			rule:  rule,
			files: typedProofTree,
			want:  invariantstest.Passes,
		},
		"seeded violation os.ReadDir": {
			rule: rule,
			files: invariantstest.With(typedProofTree, map[string]string{
				"lycaon/internal/session/workercompletion/workspace_files.go": "package workercompletion\n\nimport \"os\"\n\nfunc hasFiles(dir string) bool { entries, _ := os.ReadDir(dir); return len(entries) > 0 }\n",
			}),
			want: invariantstest.Violates,
		},
		"seeded violation filepath.WalkDir": {
			rule: rule,
			files: invariantstest.With(typedProofTree, map[string]string{
				"lycaon/internal/workflow/gates/scan.go": "package gates\n\nimport \"path/filepath\"\n\nfunc scan(dir string) { _ = filepath.WalkDir(dir, nil) }\n",
			}),
			want: invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if name == "seeded violation os.ReadDir" {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/session/workercompletion/workspace_files.go", 5, 51, invariants.ID{Call: "check", Finding: "violation", Key: "internal/session/workercompletion/workspace_files.go"})
			}
		})
	}
}
