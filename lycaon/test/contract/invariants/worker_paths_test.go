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
			"lycaon/internal/sourcefeed/types.go": "package sourcefeed\ntype Change struct { RootID, Path, FromPath string }\n",
			"lycaon/internal/sourceledger/types.go": `package sourceledger
type RecordLocation struct { Path, FromPath string }
type RecordInput struct { RecordLocation }
type TrackInput struct { Path string }
type HeldEdit struct { Path string }
`,
			"lycaon/internal/editordoc/types.go": `package editordoc
type PathRef struct { Path string }
type PromotedDocumentSync struct { Path string }
`,
			"lycaon/internal/reader/file.go": `package reader

import (
	names "strings"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

func use(c *sourcefeed.Change, in sourceledger.RecordInput, t sourceledger.TrackInput, h sourceledger.HeldEdit, ref editordoc.PathRef, sync editordoc.PromotedDocumentSync, other struct{ Path string }) string {
	return ` + expr + `
}
`,
		})
		invariantstest.Expect(t, invariants.Evaluate(fixture, rule), want, count)
	}
	check("names.TrimSpace(c.RootID) + names.TrimSpace(other.Path) + in.Path", invariantstest.Passes, 0)
	check("names.TrimSpace(in.Path) + names.TrimSpace(in.FromPath)", invariantstest.Violates, 2)
	check("names.TrimSpace(c.Path) + names.TrimSpace(c.FromPath)", invariantstest.Violates, 2)
	check("names.TrimSpace(t.Path) + names.TrimSpace(h.Path)", invariantstest.Violates, 2)
	check(`names.TrimRight(ref.Path, " ") + names.TrimSpace(sync.Path)`, invariantstest.Violates, 2)
}
