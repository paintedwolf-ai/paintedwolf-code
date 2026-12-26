package workspace

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSurveyVisitsEachNameOnce(t *testing.T) {
	for _, mode := range []string{"ordinary", "view", "indexed"} {
		t.Run(mode, func(t *testing.T) {
			t.Run("blank", func(t *testing.T) {
				checkSurveyNames(t, mode, []string{" "})
			})
			t.Run("siblings", func(t *testing.T) {
				checkSurveyNames(t, mode, []string{"d", "d ", " d", "d/d ", "d /d"})
			})
			t.Run("generated", func(t *testing.T) {
				letters := []byte(" abcd ")
				if runtime.GOOS != "windows" {
					letters = append(letters, '\\')
				}
				rng := rand.New(rand.NewPCG(31, 19))
				var dirs []string
				for range 32 {
					var name [8]byte
					for i := range name {
						name[i] = letters[rng.IntN(len(letters))]
					}
					dirs = append(dirs, string(name[:]))
				}
				checkSurveyNames(t, mode, dirs)
			})
		})
	}
}

func checkSurveyNames(t *testing.T, mode string, dirs []string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve survey root", err)
	want := make(map[string]bool)
	for _, dir := range dirs {
		testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Join(root, dir), 0o755))
		file := dir + "/child"
		testutil.FailErr(t, "create child", os.WriteFile(filepath.Join(root, file), []byte(dir), 0o644))
		want[dir], want[file] = true, false
	}
	if mode != "ordinary" {
		roots := []layeredfs.RootSpec{{ID: "r", TrunkPath: root, IsPrimary: true}}
		core, err := layeredfs.New(layeredfs.Config{ViewID: "survey", BackingDir: t.TempDir(), Roots: roots})
		testutil.FailErr(t, "create view", err)
		t.Cleanup(func() { _ = core.ReleaseView() })
		cfg := consumer.EngineConfig{Core: core, Roots: roots, MountedRootPaths: map[string]string{"r": root}}
		if mode == "indexed" {
			index := newCatalogSourceIndex(t.Name(), []adapter.PreparedRoot{{RootID: "r", SourcePath: root}})
			checkCatalogNames(t, index, want)
			cfg.Index = index
		}
		eng, err := consumer.NewEngine(cfg)
		testutil.FailErr(t, "create reader", err)
		t.Cleanup(func() { consumer.UnregisterEngine(eng) })
	}
	seen := map[string]bool{}
	err = OverlaySurveyWalk(t.Context(), root, sandbox.SurveyOptions{IncludeHidden: true}, func(e sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		dir, ok := want[e.Rel]
		if !ok || dir != e.IsDir || seen[e.Rel] || e.Abs != filepath.Join(root, e.Rel) {
			t.Fatalf("unexpected visit to %q, directory %v, repeated %v, path %q", e.Rel, e.IsDir, seen[e.Rel], e.Abs)
		}
		seen[e.Rel] = true
		if !dir {
			data, err := os.ReadFile(e.Abs)
			testutil.FailErr(t, "read child", err)
			if string(data) != filepath.ToSlash(filepath.Dir(e.Rel)) {
				t.Fatalf("%q holds the child of %q", e.Rel, data)
			}
		}
		return sandbox.SurveyContinue, nil
	})
	testutil.FailErr(t, "walk view", err)
	if len(seen) != len(want) {
		t.Fatalf("visited %v, want %v", seen, want)
	}
}

func checkCatalogNames(t *testing.T, index *catalogSourceIndex, want map[string]bool) {
	t.Helper()
	snapshot, err := sourcecatalog.Process().Observe(t.Context(), index.projectID, index.roots)
	testutil.FailErr(t, "observe folders", err)
	if len(snapshot.Entries) != len(want) {
		t.Fatalf("catalog recorded %d entries, want %d", len(snapshot.Entries), len(want))
	}
	// Prove the catalog walk terminates before using an unbounded index query.
	seen := map[string]bool{}
	err = snapshot.Walk(t.Context(), "r", ".", func(entry sourcecatalog.Entry) sourcecatalog.WalkStep {
		dir, ok := want[entry.Path]
		if !ok || dir != entry.IsDir || seen[entry.Path] {
			t.Fatalf("catalog visit to %q, directory %v, repeated %v", entry.Path, entry.IsDir, seen[entry.Path])
		}
		seen[entry.Path] = true
		return sourcecatalog.WalkContinue
	})
	testutil.FailErr(t, "walk catalog", err)
	if len(seen) != len(want) {
		t.Fatalf("catalog visited %v, want %v", seen, want)
	}
}

func TestSurveyVisitsEachPrivateChildOnce(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve survey root", err)
	roots := []layeredfs.RootSpec{{ID: "r", TrunkPath: root, IsPrimary: true}}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "subtree", BackingDir: t.TempDir(), Roots: roots})
	testutil.FailErr(t, "create view", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	index := newCatalogSourceIndex(t.Name(), []adapter.PreparedRoot{{RootID: "r", SourcePath: root}})
	eng, err := consumer.NewEngine(consumer.EngineConfig{
		Core: core, Roots: roots, MountedRootPaths: map[string]string{"r": root}, Index: index,
	})
	testutil.FailErr(t, "create reader", err)
	t.Cleanup(func() { consumer.UnregisterEngine(eng) })
	for _, name := range []string{"d", "d ", " "} {
		_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "r", Rel: name}, 0o755)
		testutil.FailErr(t, "create private directory", err)
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "r", Rel: name + "/" + name}, []byte(name), 0o644)
		testutil.FailErr(t, "create private child", err)
		dir := filepath.Join(root, name)
		var visits int
		err = OverlaySurveyWalk(t.Context(), dir, sandbox.SurveyOptions{}, func(e sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
			visits++
			if visits > 2 {
				t.Fatalf("repeated subtree under %q", name)
			}
			if e.IsDir || e.Rel != name || e.Abs != filepath.Join(dir, name) {
				t.Errorf("under %q visited %q at %q, directory %v", name, e.Rel, e.Abs, e.IsDir)
			}
			return sandbox.SurveyContinue, nil
		})
		testutil.FailErr(t, "walk private directory", err)
		if visits != 1 {
			t.Errorf("under %q got %d visits, want the only child", name, visits)
		}
	}
}
