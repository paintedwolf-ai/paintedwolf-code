package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestGitAcrossMaterializedRoots(t *testing.T) {
	ctx := t.Context()
	req := adapter.PrepareRequest{ViewID: "two-projects", RuntimeDir: t.TempDir()}
	for _, id := range []string{"primary", "other"} {
		src := t.TempDir()
		testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(src, "draft"), []byte(id), 0o600))
		gittest.InitCommit(t, src, "initial")
		req.Grants = append(req.Grants, adapter.RootGrant{RootID: id, Label: id, SourcePath: src, IsPrimary: id == "primary"})
	}
	adp := adapter.NewEagerCopyAdapter()
	view, err := adp.Prepare(ctx, req)
	testutil.FailErr(t, "prepare worker", err)
	defer func() { _, _ = adp.Release(ctx, view.ViewID) }()
	mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: t.TempDir()})
	testutil.FailErr(t, "create manager", err)
	defer func() { _ = mgr.ReleaseView(view.ViewID) }()
	testutil.FailErr(t, "bind projects", bindMaterializedViewToGitManager(ctx, mgr, "lane", view))
	capture := func() {
		t.Helper()
		_, release, err := adp.CheckpointBarrier(ctx, view.ViewID)
		testutil.FailErr(t, "capture worker files", err)
		testutil.FailErr(t, "release barrier", release())
	}
	if len(view.Roots) != 2 {
		t.Fatalf("got %d projects", len(view.Roots))
	}
	for _, root := range view.Roots {
		t.Run(root.RootID, func(t *testing.T) {
			tree := root.WorkspacePath
			path := filepath.Join(tree, "draft")
			for _, id := range []string{"other-lane", "first-job", ""} {
				if _, _, _, err := privategit.PrepareViewGitOperation(ctx, tree, id); !errors.Is(err, privategit.ErrIdentityMismatch) {
					t.Fatalf("unexpected access for %q: %v", id, err)
				}
			}
			first := []byte("edited " + root.RootID)
			testutil.FailErr(t, "edit", os.WriteFile(path, first, 0o600))
			capture()
			dir, finish, managed, err := privategit.PrepareViewGitOperation(ctx, tree, "lane")
			testutil.FailErr(t, "enter project", err)
			if !managed || dir != tree {
				t.Fatalf("project %s entered %s, managed %v", tree, dir, managed)
			}
			gittest.Run(t, dir, "restore", "--", "draft")
			testutil.FailErr(t, "finish restore", finish())
			if got, err := os.ReadFile(path); err != nil || string(got) != root.RootID {
				t.Fatalf("restored file = %q, %v", got, err)
			}
			testutil.FailErr(t, "repeat edit", os.WriteFile(path, first, 0o600))
			capture()
			got, err := view.Core.ReadFile(layeredfs.QualifiedPath{RootID: root.RootID, Rel: "draft"})
			if err != nil || string(got) != string(first) {
				t.Fatalf("captured file = %q, %v, want %q", got, err, first)
			}
		})
	}
}
