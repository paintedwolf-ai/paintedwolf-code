package workspace

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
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
			for _, dir := range []string{"sub", "sub "} {
				files[dir] = dir + ".txt"
			}
			for dir, file := range files {
				testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, dir), 0o755))
				testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, dir, file), []byte(dir), 0o644))
			}
			testutil.FailErr(t, "seed overlay", os.Mkdir(filepath.Join(root, ".paintedwolf"), 0o755))
			testutil.FailErr(t, "seed overlay file", os.WriteFile(filepath.Join(root, ".paintedwolf", "settings"), []byte("overlay"), 0o644))
			roots := []layeredfs.RootSpec{{ID: "r", TrunkPath: root, IsPrimary: true}}
			core, err := layeredfs.New(layeredfs.Config{ViewID: "subfolders", BackingDir: t.TempDir(), Roots: roots})
			testutil.FailErr(t, "create view", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			cfg := consumer.EngineConfig{Core: core, Roots: roots, MountedRootPaths: map[string]string{"r": root}}
			if indexed {
				index := newCatalogSourceIndex(t.Name(), []adapter.PreparedRoot{{RootID: "r", SourcePath: root}})
				_, err = sourcecatalog.Process().Snapshot(t.Context(), index.projectID, index.roots)
				testutil.FailErr(t, "observe trunk", err)
				cfg.Index = index
			}
			engine, err := consumer.NewEngine(cfg)
			testutil.FailErr(t, "register view", err)
			t.Cleanup(func() { consumer.UnregisterEngine(engine) })

			path := func(rel string) layeredfs.QualifiedPath {
				return layeredfs.QualifiedPath{RootID: "r", Rel: rel}
			}
			testutil.FailErr(t, "delete child", core.Unlink(path("deleted/gone"), false))
			testutil.FailErr(t, "delete folder", core.Unlink(path("deleted"), true))
			delete(files, "deleted")
			testutil.FailErr(t, "remove old child", core.Unlink(path("changed/old"), false))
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

			for _, dir := range []string{".github", "github", "d"} {
				_, err = core.Mkdir(path(dir+"/nested"), 0o755)
				testutil.FailErr(t, "create nested folder", err)
				_, err = core.WriteFile(path(dir+"/nested/private"), []byte(dir), 0o644)
				testutil.FailErr(t, "add private descendant", err)
				all[dir+"/nested"], all[dir+"/nested/private"] = true, false
			}
			checkPrunedSurvey(t, root, all)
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

func checkPrunedSurvey(t *testing.T, root string, all map[string]bool) {
	t.Helper()
	for _, rule := range []string{"hidden", "denied", "skipped", "depth"} {
		t.Run(rule, func(t *testing.T) {
			prune := func(rel string) bool {
				if rule == "hidden" {
					return strings.HasPrefix(rel, ".")
				}
				if rule == "depth" {
					return true
				}
				return rel == "github" || rel == "d"
			}
			want := maps.Clone(all)
			for rel := range all {
				parent, _, nested := strings.Cut(rel, "/")
				if prune(parent) && (nested || (rule != "skipped" && rule != "depth")) {
					delete(want, rel)
				}
			}
			opts := sandbox.SurveyOptions{IncludeHidden: rule != "hidden"}
			if rule == "depth" {
				opts.MaxDepth = 1
			}
			if rule == "denied" {
				opts.Admit = func(rel, _ string, _ bool) bool { return !prune(rel) }
			}
			seen := make(map[string]bool)
			err := OverlaySurveyWalk(t.Context(), root, opts, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
				if _, duplicate := seen[entry.Rel]; duplicate || len(seen) >= len(all) {
					t.Fatalf("unexpected visit to %q after %v", entry.Rel, seen)
				}
				seen[entry.Rel] = entry.IsDir
				if rule == "skipped" && prune(entry.Rel) {
					return sandbox.SurveySkipDir, nil
				}
				return sandbox.SurveyContinue, nil
			})
			testutil.FailErr(t, "walk with filter", err)
			if !maps.Equal(seen, want) {
				t.Errorf("got %v, want %v", seen, want)
			}
		})
	}
}

func TestSurveyFiltersPrivateChildrenBeforeIndexHasParents(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	roots := []layeredfs.RootSpec{{ID: "r", TrunkPath: root, IsPrimary: true}}
	dirs := []string{".hidden", "blocked", "open"}
	for _, dir := range dirs {
		testutil.FailErr(t, "seed directory", os.Mkdir(filepath.Join(root, dir), 0o755))
	}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "warming", BackingDir: t.TempDir(), Roots: roots})
	testutil.FailErr(t, "create view", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	index := newCatalogSourceIndex(t.Name(), []adapter.PreparedRoot{{RootID: "r", SourcePath: root}})
	engine, err := consumer.NewEngine(consumer.EngineConfig{
		Core: core, Roots: roots, MountedRootPaths: map[string]string{"r": root}, Index: index,
	})
	testutil.FailErr(t, "register view", err)
	t.Cleanup(func() { consumer.UnregisterEngine(engine) })
	for _, dir := range dirs {
		for _, file := range []string{"/first", "/second"} {
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "r", Rel: dir + file}, []byte(dir), 0o644)
			testutil.FailErr(t, "create private file", err)
		}
	}
	checks := map[string]int{}
	opts := sandbox.SurveyOptions{Admit: func(rel, abs string, isDir bool) bool {
		if isDir {
			if abs != filepath.Join(root, rel) {
				t.Errorf("folder %q reported as %q", rel, abs)
			}
			checks[rel]++
		}
		return rel != "blocked"
	}}
	var rows []string
	err = OverlaySurveyWalk(t.Context(), root, opts, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if entry.IsDir != (entry.Rel == "open") {
			t.Errorf("row %q: folder=%v", entry.Rel, entry.IsDir)
		}
		rows = append(rows, entry.Rel)
		return sandbox.SurveyContinue, nil
	})
	testutil.FailErr(t, "walk during warmup", err)
	if !maps.Equal(checks, map[string]int{"open": 1, "blocked": 1}) {
		t.Errorf("directory checks %v, want open and blocked once each", checks)
	}
	if want := []string{"open", "open/first", "open/second"}; !slices.Equal(rows, want) {
		t.Errorf("got rows %v, want %v", rows, want)
	}
}
