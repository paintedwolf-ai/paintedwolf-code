package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestGitListingCommandsStreamOutputInvariant(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "git-listing-commands-stream-output")

	base := map[string]string{
		"lycaon/internal/gitexec/run.go": `package gitexec
func Run(any, string, []string, any) ([]byte, int, error) { return nil, 0, nil }
func RunLines(any, string, []string, any, func([]byte) error) ([]byte, int, error) { return nil, 0, nil }
func RunTo(any, string, []string, any, any) ([]byte, int, error) { return nil, 0, nil }
`,
	}

	// Allowed bounded gitexec.Run calls pass.
	clean := map[string]string{
		"lycaon/internal/gitexec/run.go": base["lycaon/internal/gitexec/run.go"],
		"lycaon/internal/sample/ok.go": `package sample
import "github.com/lycaon/lycaon/internal/gitexec"
func ok() {
	_, _, _ = gitexec.Run(nil, ".", []string{"rev-list", "--count", "HEAD"}, nil)
	_, _, _ = gitexec.Run(nil, ".", []string{"rev-list", "--objects", "--quiet", "--stdin"}, nil)
	_, _, _ = gitexec.Run(nil, ".", []string{"verify-pack", "pack.idx"}, nil)
	_, _, _ = gitexec.Run(nil, ".", []string{"diff", "--quiet", "HEAD", "--", "a.go"}, nil)
	_, _, _ = gitexec.RunLines(nil, ".", []string{"for-each-ref", "--format=%(objectname)"}, nil, nil)
}
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, clean), check), invariantstest.Passes, 0)

	// Unbounded listing commands through gitexec.Run fail.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"for-each-ref", `_, _, _ = gitexec.Run(nil, ".", []string{"for-each-ref", "--format=%(objectname)"}, nil)`},
		{"rev-list objects", `_, _, _ = gitexec.Run(nil, ".", []string{"rev-list", "--objects", "--stdin"}, nil)`},
		{"cat-file batch-check", `_, _, _ = gitexec.Run(nil, ".", []string{"cat-file", "--batch-check"}, nil)`},
		{"verify-pack -v", `_, _, _ = gitexec.Run(nil, ".", []string{"verify-pack", "-v", "pack.idx"}, nil)`},
		{"diff --name-only", `_, _, _ = gitexec.Run(nil, ".", []string{"diff", "--name-only", "--diff-filter=U"}, nil)`},
		{"ls-tree via local args", `args := []string{"ls-tree", "-r", "-z", "HEAD"}; _, _, _ = gitexec.Run(nil, ".", args, nil)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bad := map[string]string{
				"lycaon/internal/gitexec/run.go": base["lycaon/internal/gitexec/run.go"],
				"lycaon/internal/sample/bad.go":  "package sample\nimport \"github.com/lycaon/lycaon/internal/gitexec\"\nfunc bad() {\n\t" + tc.body + "\n}\n",
			}
			result := invariants.Evaluate(invariantstest.Fixture(t, bad), check)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			site := invariants.ID{Call: "check", Finding: "violation", Key: "internal/sample/bad.go:bad"}
			invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/sample/bad.go", 4, 2+strings.Index(tc.body, "gitexec.Run"), site)
		})
	}
}
