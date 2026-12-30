package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

func TestModuleEvidence(t *testing.T) {
	const prefix = "module example.org/shop\ngo 1.25.0\n"
	const manifest = prefix + "require example.org/lib v1.2.3\n"
	const file = "package shop\nimport \"example.org/lib\"\nfunc Total(){ lib.Price() }\n"
	for _, test := range []struct{ name, mod, code, extra, version string }{
		{"release", manifest, file, "", "v1.2.3"},
		{"draft", manifest, file, "", "v1.2.4"},
		{"missing", "", file, "", ""},
		{"workspace", manifest, file, "go.work", ""},
		{"alias", manifest, strings.Replace(file, "import ", "import lib ", 1), "", ""},
		{"subpath", manifest, strings.Replace(file, "/lib", "/lib/other", 1), "", ""},
		{"replacement", manifest + "replace example.org/lib => ../untrusted\n", file, "", ""},
		{"excluded", manifest + "exclude example.org/lib v1.2.3\n", file, "", ""},
		{"indirect", prefix + "require example.org/lib v1.2.3 // indirect\n", file, "", ""},
		{"duplicate", manifest + "require example.org/lib v1.2.4\n", file, "", ""},
		{"broken source", manifest, file + "func bad(\n", "", ""},
		{"malformed", manifest + "require (\n", file, "", ""},
		{"pseudo", prefix + "require example.org/lib v0.0.0-20231212121212-123456789abc\n", file, "", ""},
		{"build", prefix + "require example.org/lib v1.2.3+build\n", file, "", ""},
		{"test", manifest, file, "app_test.go", ""},
		{"tool", manifest + "tool example.org/lib\n", file, "", ""},
		{"ignored", manifest, file, ".gitignore", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, text string) {
				testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, name), []byte(text), 0600))
			}
			if test.mod != "" {
				write("go.mod", test.mod)
			}
			switch test.extra {
			case "go.work":
				write(test.extra, "go 1.25.0\nuse .\n")
			case ".gitignore":
				write(test.extra, "go.mod\n")
			}
			if test.name == "test" {
				write(test.extra, test.code)
			} else {
				write("app.go", test.code)
			}
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			if test.name == "draft" {
				tc.Source.EditorDocuments = &databaseDrafts{drafts: map[string]tools.EditorDocumentText{
					"go.mod": {ID: "mod", Path: "go.mod", RootID: "r1", Revision: 1, Text: strings.Replace(manifest, "v1.2.3", test.version, 1), Dirty: true},
				}}
			}
			view, src, _ := scopedSource(t, root, tc)
			before := view.Capture
			opened := 0
			view.Capture = func(ctx context.Context, p string) (sourceview.InventoryCapture, error) {
				if filepath.Base(p) == "go.mod" {
					opened++
				}
				return before(ctx, p)
			}
			_, err := src.Load(t.Context(), []string{"capabilities"})
			testutil.FailErr(t, "metadata", err)
			if opened != 0 || view.module.release != nil {
				t.Fatal("metadata read opened a module")
			}
			got, err := src.Load(t.Context(), []string{"package_evidence"})
			testutil.FailErr(t, "module witnesses", err)
			rows := got.Tables["package_evidence"]
			if test.version == "" {
				if len(rows) > 0 {
					t.Fatalf("inferred %v", rows)
				}
				return
			}
			if len(rows) != 1 || rows[0][0] != "go" || rows[0][1] != "example.org/lib" || rows[0][2] != test.version || rows[0][3] != "" || rows[0][4] != "require" || rows[0][5] != "app.go" || rows[0][6] != int64(2) || rows[0][10] != "go.mod" || rows[0][11] != int64(3) || rows[0][13] != databaseFile(t.Context(), "go.mod", strings.Replace(manifest, "v1.2.3", test.version, 1)).Digest {
				t.Fatalf("missing direct witness %v diagnostics=%v", rows, got.Tables["diagnostics"])
			}
			second, ordered, _ := scopedSource(t, root, tc)
			files, err := ordered.Load(t.Context(), []string{"files"})
			testutil.FailErr(t, "prior inventory", err)
			if len(files.Tables["files"]) != 1 || second.module.release != nil {
				t.Fatal("manifest leaked or was parsed eagerly")
			}
			checkWitness := func(source *graph.Source, revoked bool) {
				t.Helper()
				result, err := source.Load(t.Context(), []string{"package_evidence"})
				if revoked {
					if !errors.Is(err, graph.ErrRevoked) || result.Tables != nil {
						t.Fatalf("manifest delivered after editor change: %+v %v", result, err)
					}
					return
				}
				testutil.FailErr(t, "ordered witnesses", err)
				if !reflect.DeepEqual(got, result) {
					t.Fatalf("query order changed witness %v %v", got, result)
				}
			}
			checkWitness(ordered, false)
			// Keep a separate pin where the manifest has not been parsed yet.
			// Disk bytes stay pinned. An editor generation change revokes both
			// the unparsed manifest and a previously delivered witness.
			_, pending, _ := scopedSource(t, root, tc)
			_, err = pending.Load(t.Context(), []string{"files"})
			testutil.FailErr(t, "deferred module", err)
			next := strings.Replace(manifest, "v1.2.3", "v1.2.5", 1)
			if test.name == "draft" {
				docs := tc.Source.EditorDocuments.(*databaseDrafts)
				draft := docs.drafts["go.mod"]
				draft.Revision++
				draft.Text = next
				docs.drafts["go.mod"] = draft
			} else {
				write("go.mod", next)
			}
			checkWitness(pending, test.name == "draft")
			_, fresh, _ := scopedSource(t, root, tc)
			changed, err := fresh.Load(t.Context(), []string{"package_evidence"})
			testutil.FailErr(t, "fresh module", err)
			if updated := changed.Tables["package_evidence"]; len(updated) != 1 || updated[0][2] != "v1.2.5" || changed.ContentDigest == got.ContentDigest {
				t.Fatalf("stale requirement %v", updated)
			}
			checkWitness(src, test.name == "draft")
			// Unwatched first scan captures go.mod once and verifies it once; later loads reuse the pin.
			if opened > 2 || test.name == "draft" && opened != 0 {
				t.Fatalf("pin violated opens=%d", opened)
			}
		})
	}
}
