package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerReadsNoRegisteredProjectRootsInvariant(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-reads-no-registered-project-roots")
	base := map[string]string{
		"lycaon/internal/project/roots.go":            "package project\nfunc RootRefsFrom(any) []any { return nil }\nfunc SubstituteWorktreeRoots(any, any) []any { return nil }\n",
		"lycaon/internal/worker/workspace_roots.go":   "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc TaskRootRefs() { _ = project.RootRefsFrom(nil) }\n",
		"lycaon/internal/worker/workspace_claim.go":   "package worker\nfunc claim() { TaskRootRefs() }\n",
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {files: base, want: invariantstest.Passes},
		"direct RootRefsFrom in worker": {
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/worker/workspace_claim.go": "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc claim() { _ = project.RootRefsFrom(nil) }\n",
			}),
			want: invariantstest.Violates,
		},
		"second worktree substitution in worker": {
			files: invariantstest.With(base, map[string]string{
				"lycaon/internal/worker/workspace_roots.go": "package worker\nimport \"github.com/lycaon/lycaon/internal/project\"\nfunc TaskRootRefs() { _ = project.SubstituteWorktreeRoots(nil, nil) }\n",
			}),
			want: invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, 0)
		})
	}
}
