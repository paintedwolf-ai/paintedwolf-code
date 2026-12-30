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
	check := func(expr string, want invariantstest.Outcome, fields ...string) {
		t.Helper()
		fixture := invariantstest.Fixture(t, map[string]string{
			"lycaon/internal/repochange/types.go":          "package repochange\ntype WorktreeChange struct { Path string }\n",
			"lycaon/internal/coordinationrecords/types.go": "package coordinationrecords\ntype OverlayPathEntry struct { Path string }\n",
			"lycaon/internal/layeredfs/types.go":           "package layeredfs\ntype QualifiedPath struct { RootID, Rel string }\n",
			"lycaon/internal/sandbox/types.go":             "package sandbox\ntype SurveyEntry struct { Rel string }\n",
			"lycaon/internal/sourcecatalog/types.go":       "package sourcecatalog\ntype Entry struct { Path, Parent string }\n",
			"lycaon/internal/sourcefeed/types.go":          "package sourcefeed\ntype Change struct { RootID, Path, FromPath string }\n",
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
			"lycaon/pkg/pathglob/path.go": "package pathglob\nfunc NormalizeRel(value string) string { return value }\n",
			"lycaon/internal/worker/file.go": `package worker

import (
	names "strings"
	"github.com/lycaon/lycaon/pkg/pathglob"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/coordinationrecords"
	fs "github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

type promoteMutation struct { path string }

func use(plan promoteMutation, report repochange.WorktreeChange, row coordinationrecords.OverlayPathEntry, q *fs.QualifiedPath, s sandbox.SurveyEntry, entry sourcecatalog.Entry, c *sourcefeed.Change, in sourceledger.RecordInput, t sourceledger.TrackInput, h sourceledger.HeldEdit, ref editordoc.PathRef, sync editordoc.PromotedDocumentSync, other struct{ Rel, Path string }) string {
	return names.TrimSpace(other.Rel) + pathglob.NormalizeRel(other.Rel) + ` + expr + `
}
`,
		})
		result := invariants.Evaluate(fixture, rule)
		invariantstest.Expect(t, result, want, len(fields))
		for i, field := range fields {
			const file = "internal/worker/file.go"
			col := result.Violations[i].Column
			if col <= 0 {
				t.Fatalf("expected non-zero column for %s:19", file)
			}
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 19, col, invariants.ID{Call: "check", Finding: "violation", Key: file + ":use:" + field})
		}
	}
	check("names.TrimSpace(q.RootID) + names.TrimSpace(other.Rel) + q.Rel", invariantstest.Passes)
	check("pathglob.NormalizeRel(plan.path)", invariantstest.Violates, "path")
	check("names.TrimSpace(report.Path)", invariantstest.Violates, "Path")
	check("names.TrimSpace(row.Path)", invariantstest.Violates, "Path")
	check("names.TrimSpace(s.Rel)", invariantstest.Violates, "Rel")
	check("names.TrimSpace(entry.Path) + names.TrimSpace(entry.Parent)", invariantstest.Violates, "Path", "Parent")
	check("names.TrimSpace(q.Rel)", invariantstest.Violates, "Rel")
	check(`names.TrimRight(q.Rel, " ")`, invariantstest.Violates, "Rel")
	check("names.TrimSpace(c.RootID) + names.TrimSpace(other.Path) + in.Path", invariantstest.Passes)
	check("names.TrimSpace(in.Path) + names.TrimSpace(in.FromPath)", invariantstest.Violates, "Path", "FromPath")
	check("names.TrimSpace(c.Path) + names.TrimSpace(c.FromPath)", invariantstest.Violates, "Path", "FromPath")
	check("names.TrimSpace(t.Path) + names.TrimSpace(h.Path)", invariantstest.Violates, "Path", "Path")
	check(`names.TrimRight(ref.Path, " ") + names.TrimSpace(sync.Path)`, invariantstest.Violates, "Path", "Path")
}
