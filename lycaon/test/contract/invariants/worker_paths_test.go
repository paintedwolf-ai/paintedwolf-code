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
			"lycaon/internal/layeredfs/types.go": "package layeredfs\ntype QualifiedPath struct { RootID, Rel string }\n",
			"lycaon/internal/layeredfs/adapter/file.go": `package adapter

import (
	names "strings"
	fs "github.com/lycaon/lycaon/internal/layeredfs"
)

func use(q *fs.QualifiedPath, other struct{ Rel string }) string {
	return ` + expr + `
}
`,
		})
		invariantstest.Expect(t, invariants.Evaluate(fixture, rule), want, count)
	}
	check("names.TrimSpace(q.RootID) + names.TrimSpace(other.Rel) + q.Rel", invariantstest.Passes, 0)
	check("names.TrimSpace(q.Rel)", invariantstest.Violates, 1)
	check(`names.TrimRight(q.Rel, " ")`, invariantstest.Violates, 1)
}
