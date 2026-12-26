package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerNamesAreLiteral(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-paths-keep-their-spelling")
	check := func(expr string, want invariantstest.Outcome, count int) {
		t.Helper()
		fixture := invariantstest.Fixture(t, map[string]string{
			"lycaon/internal/layeredfs/types.go":     "package layeredfs\ntype QualifiedPath struct { RootID, Rel string }\n",
			"lycaon/internal/sandbox/types.go":       "package sandbox\ntype SurveyEntry struct { Rel string }\n",
			"lycaon/internal/sourcecatalog/types.go": "package sourcecatalog\ntype Entry struct { Path, Parent string }\n",
			"lycaon/internal/reader/file.go": `package reader

import (
	names "strings"
	fs "github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

func use(q *fs.QualifiedPath, s sandbox.SurveyEntry, c sourcecatalog.Entry, other struct{ Rel string }) string {
	return ` + expr + `
}
`,
		})
		invariantstest.Expect(t, invariants.Evaluate(fixture, rule), want, count)
	}
	check("names.TrimSpace(q.RootID) + names.TrimSpace(other.Rel) + q.Rel", invariantstest.Passes, 0)
	check("names.TrimSpace(s.Rel)", invariantstest.Violates, 1)
	check("names.TrimSpace(c.Path) + names.TrimSpace(c.Parent)", invariantstest.Violates, 2)
	check("names.TrimSpace(q.Rel)", invariantstest.Violates, 1)
	check(`names.TrimRight(q.Rel, " ")`, invariantstest.Violates, 1)
}
