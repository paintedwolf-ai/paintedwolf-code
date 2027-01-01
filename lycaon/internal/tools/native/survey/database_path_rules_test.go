package survey

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// The session database shows nothing of a file that a path rule closes, and
// says that it left the file out, whether its rows come from the file, its
// unsaved text or what an earlier call stored.
func TestTheDatabaseLeavesOutWhatAPathRuleCloses(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
	tc.Source.EditorDocuments = docs
	for _, name := range []string{"open.py", "closed.py"} {
		writeSurveyFixtureFile(t, root, name, []byte("def saved(): return 1\n"))
	}
	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema", err)
	column := objects[slices.IndexFunc(objects, func(o schema.Object) bool { return o.Name == "definitions" })].Position("path")
	closed := filepath.Join(root, "closed.py")

	paths := func(tc tools.ToolContext, stored bool) []string {
		t.Helper()
		view, source, _ := scopedSource(t, root, tc)
		var snapshot relation.Snapshot
		if stored {
			view.Catalog = catalog
			var answered bool
			snapshot, answered, err = source.LoadQuestion(t.Context(), []string{"definitions"}, relation.Question{})
			if !answered {
				t.Fatalf("stored facts do not answer: %v", err)
			}
		} else {
			snapshot, err = source.Load(t.Context(), []string{"definitions"})
		}
		testutil.FailErr(t, "definitions", err)
		var out []string
		for _, row := range snapshot.Tables["definitions"] {
			out = append(out, row[column].(string))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	for _, step := range []string{"saved", "unsaved"} {
		if step == "unsaved" {
			docs.drafts["closed.py"] = tools.EditorDocumentText{ID: "closed", Path: "closed.py", RootID: "r1", Revision: 1, Text: "def unsaved(): return 2\n"}
		}
		for _, stored := range []bool{true, false} {
			if got := paths(tc, stored); !slices.Equal(got, []string{"closed.py", "open.py"}) {
				t.Fatalf("%s, stored %v: without a rule the database lists %v", step, stored, got)
			}
			for _, asks := range []bool{false, true} {
				ruled := tc
				ruled.Effects.Out = &tools.ToolInvocationOut{}
				ruled.Files.ClosedPlaces = pathrule.Close([]pathrule.Rule{{Below: root, Pattern: "closed.py", Named: "closed.py", Asks: asks}})
				if got := paths(ruled, stored); !slices.Equal(got, []string{"open.py"}) {
					t.Errorf("%s, stored %v, asks %v: the database lists %v", step, stored, asks, got)
				}
				left := ruled.Effects.Out.Facts.LeftOut
				if len(left) != 1 || left[0].Path != closed || left[0].Asks != asks {
					t.Errorf("%s, stored %v, asks %v: the result names %+v as left out", step, stored, asks, left)
				}
				ruled.Files.ClosedPlaces = ruled.Files.ClosedPlaces.Open(closed, pathrule.Read)
				if got := paths(ruled, stored); asks && len(got) != 2 {
					t.Errorf("%s, stored %v: after the approval the database lists %v", step, stored, got)
				}
			}
		}
	}
}
