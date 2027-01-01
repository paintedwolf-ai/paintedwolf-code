package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestSourceComparisonsAskWhatWasLeftOut(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, failclosed.Family, "source-comparisons-ask-what-was-left-out")
	const path = "internal/scan/generation.go"
	for name, tc := range map[string]struct {
		body string
		want invariantstest.Outcome
	}{
		"asks the gaps":       {"gaps := sourcesnapshot.Gaps{}; store.Diff(func(path string) { if !gaps.Unread(path) { gone(path) } })", invariantstest.Passes},
		"asks the comparison": {"both := sourcesnapshot.Comparison{}; store.Diff(func(path string) { if both.Observed(path) { gone(path) } })", invariantstest.Passes},
		"asks nothing":        {"store.Diff(func(path string) { gone(path) })", invariantstest.Violates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/sourcesnapshot/diff.go": `package sourcesnapshot
type Store struct{}
func (s *Store) Diff(fn func(string)) { fn("a.go") }
type Comparison struct{}
func (Comparison) Observed(string) bool { return true }
type Gaps map[string]bool
func (g Gaps) Unread(path string) bool { return g[path] }
`,
				"lycaon/" + path: "package scan\nimport \"github.com/lycaon/lycaon/internal/sourcesnapshot\"\nfunc gone(string) {}\nfunc generation(store *sourcesnapshot.Store) {\n" + tc.body + "\n}\n",
			}), rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/"+path, 5, 1, invariants.ID{Call: "check", Finding: "violation", Key: path + ":generation"})
			}
		})
	}
}
