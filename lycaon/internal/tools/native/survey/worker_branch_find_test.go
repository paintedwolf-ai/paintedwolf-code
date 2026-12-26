package survey

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer/consumertest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestWorkerFindRespectsProfileFolders(t *testing.T) {
	for _, mode := range []string{"live", "indexed"} {
		t.Run(mode, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve root", err)
			tctx := nativefixture.Context(root)
			tctx.Source.WorkerBranchRoot = root
			tctx.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
			id := tctx.Source.Roots[0].ID
			roots := []layeredfs.RootSpec{{ID: id, TrunkPath: root, IsPrimary: true}}
			core, err := layeredfs.New(layeredfs.Config{ViewID: "find", BackingDir: t.TempDir(), Roots: roots})
			testutil.FailErr(t, "create view", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			cfg := consumer.EngineConfig{Core: core, Roots: roots, MountedRootPaths: map[string]string{id: root}}
			if mode == "indexed" {
				cfg.Index = consumertest.IndexFunc(func(context.Context, consumer.SourceIndexQuery) (consumer.SourceIndexResult, error) {
					return consumer.SourceIndexResult{Coverage: consumer.CoverageComplete}, nil
				})
			}
			engine, err := consumer.NewEngine(cfg)
			testutil.FailErr(t, "register view", err)
			t.Cleanup(func() { consumer.UnregisterEngine(engine) })
			for _, dir := range []string{"src", "docs"} {
				_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: id, Rel: dir}, 0o755)
				testutil.FailErr(t, "create private folder", err)
				_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: id, Rel: dir + "/notes.txt"}, []byte(dir), 0o644)
				testutil.FailErr(t, "create private child", err)
			}
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
				{ID: tctx.ProfileID(), ReadGlobs: []string{"src/**"}},
			})
			records, total, err := ProbeFindRecords(t.Context(), boundary, nil, tctx, ".", "*.txt", "notes", 8)
			testutil.FailErr(t, "find notes", err)
			if total != 1 || len(records) != 1 || records[0].Path != "src/notes.txt" {
				t.Errorf("got %d results %v, want only src/notes.txt", total, records)
			}
		})
	}
}
