package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

// The manifest that decides what an import names is captured, pinned and
// revoked like the source that uses it.
func TestManifestIsPinnedWithItsSource(t *testing.T) {
	const named, renamed = "module example.org/shop\n", "module example.org/other\n"
	for _, test := range []struct {
		name, disk, draft, ignored string
		calls                      int
	}{
		{"disk", named, "", "", 1},
		{"draft", renamed, named, "", 1},
		{"missing", "", "", "", 0},
		{"ignored", named, "", "go.mod\n", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, text string) {
				full := filepath.Join(root, name)
				testutil.FailErr(t, "directory", os.MkdirAll(filepath.Dir(full), 0700))
				testutil.FailErr(t, "fixture", os.WriteFile(full, []byte(text), 0600))
			}
			if test.disk != "" {
				write("go.mod", test.disk)
			}
			if test.ignored != "" {
				write(".gitignore", test.ignored)
			}
			write("app.go", "package shop\n\nimport \"example.org/shop/price\"\n\nfunc Total() int { return price.Of() }\n")
			write("price/price.go", "package price\n\nfunc Of() int { return 1 }\n")
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
			edit := func(revision int64, text string) {
				docs.drafts["go.mod"] = tools.EditorDocumentText{ID: "mod", Path: "go.mod", RootID: "r1", Revision: revision, Text: text, Dirty: true}
			}
			if test.draft != "" {
				edit(1, test.draft)
				tc.Source.EditorDocuments = docs
			}
			calls := func(source *graph.Source) int {
				t.Helper()
				got, err := source.Load(t.Context(), []string{"calls"})
				testutil.FailErr(t, "calls", err)
				return len(got.Tables["calls"])
			}

			view, src, _ := scopedSource(t, root, tc)
			capture, opened := view.Capture, 0
			view.Capture = func(ctx context.Context, p string) (sourceview.InventoryCapture, error) {
				if filepath.Base(p) == "go.mod" {
					opened++
				}
				return capture(ctx, p)
			}
			_, err := src.Load(t.Context(), []string{"capabilities"})
			testutil.FailErr(t, "capabilities", err)
			if opened != 0 {
				t.Fatal("a read without files opened the manifest")
			}
			if got := calls(src); got != test.calls {
				t.Fatalf("calls %d, want %d", got, test.calls)
			}
			if test.calls == 0 {
				return
			}

			_, pending, _ := scopedSource(t, root, tc)
			files, err := pending.Load(t.Context(), []string{"files"})
			testutil.FailErr(t, "files", err)
			if len(files.Tables["files"]) != 2 {
				t.Fatalf("files %v, want the two sources", files.Tables["files"])
			}
			if test.draft != "" {
				edit(2, renamed)
			} else {
				write("go.mod", renamed)
			}
			for name, source := range map[string]*graph.Source{"read": src, "listed": pending} {
				got, err := source.Load(t.Context(), []string{"calls"})
				if test.draft != "" || name == "listed" {
					if !errors.Is(err, graph.ErrRevoked) || got.Tables != nil {
						t.Fatalf("%s: answered after its manifest was edited: %v %v", name, got.Tables, err)
					}
					continue
				}
				testutil.FailErr(t, name, err)
				if len(got.Tables["calls"]) != test.calls {
					t.Fatalf("%s: pinned calls changed: %v", name, got.Tables["calls"])
				}
			}
			_, fresh, _ := scopedSource(t, root, tc)
			if got := calls(fresh); got != 0 {
				t.Fatalf("calls %d after the module was renamed, want none", got)
			}
			// Allow one extra confirmation open when the manifest is unsettled
			// on coarse-clock filesystems.
			if opened > 3 || test.name == "draft" && opened != 0 {
				t.Fatalf("one snapshot opened the manifest %d times", opened)
			}
		})
	}
}
