package workspace

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSurveyWalkListsOnlyDescendantsOfEachFolder(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		name := "live"
		if indexed {
			name = "indexed"
		}
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve root", err)
			files := map[string]string{
				".github": "workflow", "github": "neighbor",
				"..x": "two", ".x": "one", "x": "none",
				"two words": "a b", "changed": "old", "deleted": "gone",
			}
			for dir, file := range files {
				testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, dir), 0o755))
				testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, dir, file), []byte(dir), 0o644))
			}
			roots := []layeredfs.RootSpec{{ID: "r", TrunkPath: root, IsPrimary: true}}
			core, err := layeredfs.New(layeredfs.Config{ViewID: "subfolders", BackingDir: t.TempDir(), Roots: roots})
			testutil.FailErr(t, "create view", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			cfg := consumer.EngineConfig{Core: core, Roots: roots, MountedRootPaths: map[string]string{"r": root}}
			if indexed {
				index := newCatalogSourceIndex(t.Name(), []adapter.PreparedRoot{{RootID: "r", SourcePath: root}})
				_, err = sourcecatalog.Process().Observe(t.Context(), index.projectID, index.roots)
				testutil.FailErr(t, "observe trunk", err)
				cfg.Index = index
			}
			engine, err := consumer.NewEngine(cfg)
			testutil.FailErr(t, "register view", err)
			t.Cleanup(func() { consumer.UnregisterEngine(engine) })

			path := func(rel string) layeredfs.QualifiedPath {
				return layeredfs.QualifiedPath{RootID: "r", Rel: rel}
			}
			testutil.FailErr(t, "delete folder", core.RemoveAll(path("deleted")))
			delete(files, "deleted")
			testutil.FailErr(t, "remove old child", core.RemoveAll(path("changed/old")))
			_, err = core.Mkdir(path("d"), 0o755)
			testutil.FailErr(t, "create private folder", err)
			for dir, file := range map[string]string{"d": "d", "changed": "new"} {
				_, err = core.WriteFile(path(dir+"/"+file), []byte(file), 0o644)
				testutil.FailErr(t, "write child", err)
				files[dir] = file
			}
			all := make(map[string]bool)
			for dir, file := range files {
				all[dir], all[dir+"/"+file] = true, false
				t.Run(dir, func(t *testing.T) {
					checkSurveyFolder(t, filepath.Join(root, dir), map[string]bool{file: false})
				})
			}
			t.Run("root", func(t *testing.T) { checkSurveyFolder(t, root, all) })
		})
	}
}

func checkSurveyFolder(t *testing.T, dir string, want map[string]bool) {
	t.Helper()
	seen := make(map[string]bool)
	err := OverlaySurveyWalk(t.Context(), dir, sandbox.SurveyOptions{IncludeHidden: true}, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if _, duplicate := seen[entry.Rel]; duplicate || len(seen) > len(want) {
			t.Fatalf("unexpected visit to %q under %q after %v", entry.Rel, dir, seen)
		}
		if entry.Abs != filepath.Join(dir, entry.Rel) || entry.Depth != 1+strings.Count(entry.Rel, "/") {
			t.Errorf("%q under %q reported as %q at depth %d", entry.Rel, dir, entry.Abs, entry.Depth)
		}
		seen[entry.Rel] = entry.IsDir
		return sandbox.SurveyContinue, nil
	})
	testutil.FailErr(t, "walk folder", err)
	if !maps.Equal(seen, want) {
		t.Errorf("walked %q, got %v, want %v", dir, seen, want)
	}
}
