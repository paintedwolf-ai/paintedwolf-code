package survey

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer/consumertest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestWorkerFindRespectsProfileFolders(t *testing.T) {
	for _, mode := range []string{"project", "live", "indexed", "warming"} {
		t.Run(mode, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve root", err)
			tctx := nativefixture.Context(root)
			id := tctx.Source.Roots[0].ID
			final := map[string]string{"changed.txt": "replacement", "added.txt": "addition"}
			dirs := []string{"src/nested", "src/blocked", "docs/nested"}
			for _, dir := range dirs {
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Join(root, dir), 0o755))
				testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, dir, "changed.txt"), []byte("original"), 0o644))
			}
			if mode == "project" {
				for _, dir := range dirs {
					for file, body := range final {
						testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(root, dir, file), []byte(body), 0o644))
					}
				}
			} else {
				tctx.Source.WorkerBranchRoot = root
				tctx.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
				prepareFindBranch(t, root, id, mode, dirs, final)
			}
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
				{ID: tctx.ProfileID(), ReadGlobs: []string{"src/nested/changed.txt"}},
			})
			catalog := sourcecatalog.New()
			results, total, err := probeFind(t.Context(), boundary, catalog, tctx, ".", "*.txt", "notes", 8)
			testutil.FailErr(t, "find notes", err)
			seen := make(map[string]int64)
			for _, result := range results {
				if result.Size == nil {
					t.Fatalf("missing size for %q", result.Path)
				}
				seen[result.Path] = *result.Size
			}
			records, count, err := ProbeFindRecords(t.Context(), boundary, catalog, tctx, ".", "*.txt", "notes", 8)
			testutil.FailErr(t, "find records", err)
			want := map[string]int64{"src/nested/added.txt": 8, "src/nested/changed.txt": 11}
			if total != len(want) || !maps.Equal(seen, want) || count != len(want) || len(records) != len(want) {
				t.Fatalf("got %d results %v, records %v, want %v", total, seen, records, want)
			}
			for _, record := range records {
				if _, ok := want[record.Path]; !ok {
					t.Errorf("unexpected record for %q", record.Path)
				}
			}
		})
	}
}

func prepareFindBranch(t *testing.T, root, id, mode string, dirs []string, final map[string]string) {
	t.Helper()
	roots := []layeredfs.RootSpec{{ID: id, TrunkPath: root, IsPrimary: true}}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "find", BackingDir: t.TempDir(), Roots: roots})
	testutil.FailErr(t, "create view", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	cfg := consumer.EngineConfig{Core: core, Roots: roots, MountedRootPaths: map[string]string{id: root}}
	if mode != "live" {
		cfg.Index = consumertest.IndexFunc(func(context.Context, consumer.SourceIndexQuery) (consumer.SourceIndexResult, error) {
			if mode == "warming" {
				return consumer.SourceIndexResult{Coverage: consumer.CoverageAbsent}, nil
			}
			index := consumer.SourceIndexResult{Coverage: consumer.CoverageComplete}
			for _, dir := range append([]string{"docs", "src"}, dirs...) {
				index.Entries = append(index.Entries, consumer.SourceIndexEntry{
					Path: layeredfs.QualifiedPath{RootID: id, Rel: dir}, Kind: layeredfs.EntryDirectory,
				})
			}
			for _, dir := range dirs {
				index.Entries = append(index.Entries, consumer.SourceIndexEntry{
					Path: layeredfs.QualifiedPath{RootID: id, Rel: dir + "/changed.txt"}, Kind: layeredfs.EntryRegular, Size: 8,
				})
			}
			return index, nil
		})
	}
	engine, err := consumer.NewEngine(cfg)
	testutil.FailErr(t, "register view", err)
	t.Cleanup(func() { consumer.UnregisterEngine(engine) })
	for _, dir := range dirs {
		for file, body := range final {
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: id, Rel: dir + "/" + file}, []byte(body), 0o644)
			testutil.FailErr(t, "write private file", err)
		}
	}
}
