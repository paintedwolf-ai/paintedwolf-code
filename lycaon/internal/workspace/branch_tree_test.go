package workspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// A running worker's change list comes from its view, whichever provider prepared it.
func TestBranchTreeAnswersFromTheViewOnEveryProvider(t *testing.T) {
	cases := []struct {
		name    string
		manager func(t *testing.T, state string) *workspace.Manager
		kind    adapter.PreparationKind
	}{
		{"materialized", func(t *testing.T, state string) *workspace.Manager {
			return workspace.NewManager(enginepaths.WorkerBranchesRootUnder(state), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
		}, adapter.PreparationMaterialized},
		{"mounted", func(t *testing.T, state string) *workspace.Manager {
			admissiontest.Enable(t)
			testutil.RequireConfinement(t, confine.Available())
			selector := workspace.HostSelector()
			selector.BudgetFor = adaptertest.ZeroBudget
			branches := enginepaths.WorkerBranchesRootUnder(state)
			privateGit, err := workspace.OpenPrivateGit(branches)
			testutil.FailErr(t, "open private Git", err)
			return workspace.NewManager(branches, selector, workspace.Filesystem{}).WithPrivateGit(privateGit)
		}, adapter.PreparationMounted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve state", err)
			t.Setenv("LYCAON_CONFIG_DIR", state)
			source := t.TempDir()
			for name, body := range map[string]string{"edit.txt": "before\n", "gone.txt": "gone\n", "kept.txt": "kept\n"} {
				testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(source, name), []byte(body), 0o644))
			}
			mgr := tc.manager(t, state)
			_, err = mgr.RecoverWorkerViews(t.Context())
			testutil.FailErr(t, "recover before creating the view", err)
			binding, err := mgr.CreateWorkerWorkspace(context.Background(), source, "job-tree")
			var refused *adapter.AdapterError
			if errors.As(err, &refused) {
				switch refused.ReasonCode {
				case adapter.ReasonFUSEDeviceUnavailable, adapter.ReasonFUSEHelperUnavailable, adapter.ReasonUnsupportedPlatform:
					t.Skipf("this host cannot mount a view: %s", refused.ReasonCode)
				default:
				}
			}
			testutil.FailErr(t, "create branch", err)
			t.Cleanup(func() { _ = mgr.DestroyWorkerWorkspace(context.Background(), binding) })
			if binding.View == nil || binding.View.Facts.PreparationKind != tc.kind {
				t.Fatalf("prepared %+v, want %s", binding.View, tc.kind)
			}

			testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, "edit.txt"), []byte("after\n"), 0o644))
			testutil.FailErr(t, "delete", os.Remove(filepath.Join(binding.Root, "gone.txt")))
			testutil.FailErr(t, "create", os.WriteFile(filepath.Join(binding.Root, "new.txt"), []byte("new\n"), 0o644))

			roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: source, IsPrimary: true}}
			changes, ok, err := workspace.BranchTreeChanges(t.Context(), state, binding.Root, roots)
			testutil.FailErr(t, "changes", err)
			want := []workspacebaseline.Change{
				{RootID: "primary", ScopeRel: "edit.txt", Path: "edit.txt", Kind: workspacebaseline.ChangeModified},
				{RootID: "primary", ScopeRel: "gone.txt", Path: "gone.txt", Kind: workspacebaseline.ChangeDeleted},
				{RootID: "primary", ScopeRel: "new.txt", Path: "new.txt", Kind: workspacebaseline.ChangeCreated},
			}
			if !ok || !slices.Equal(changes, want) {
				t.Fatalf("changes = %+v ok=%v, want %+v", changes, ok, want)
			}

			comparison, ok, err := workspace.BranchPathChange(t.Context(), state, binding.Root, roots, "edit.txt")
			testutil.FailErr(t, "path change", err)
			if !ok || comparison.Kind != workspacebaseline.ChangeModified || comparison.Before != "before\n" || comparison.After != "after\n" {
				t.Fatalf("comparison = %+v ok=%v", comparison, ok)
			}
			kept, _, err := workspace.BranchPathChange(t.Context(), state, binding.Root, roots, "kept.txt")
			testutil.FailErr(t, "unchanged path", err)
			if kept.Kind != "" || kept.Absent {
				t.Fatalf("an untouched file compared as %+v", kept)
			}

			testutil.FailErr(t, "move", os.Rename(filepath.Join(binding.Root, "kept.txt"), filepath.Join(binding.Root, "moved.txt")))
			move := workspacebaseline.PathMove{From: "kept.txt", To: "moved.txt"}
			unchanged, _, err := workspace.BranchMovesUnchanged(t.Context(), state, binding.Root, roots, []workspacebaseline.PathMove{move})
			testutil.FailErr(t, "moves", err)
			if !unchanged[move] {
				t.Fatal("a moved file with its base bytes was not recognised")
			}
		})
	}
}

func TestBranchTreeDistinguishesPrimaryFolderFromRootLabel(t *testing.T) {
	state := t.TempDir()
	roots := []projectroot.RootRef{
		{ID: "p", Label: "primary", Path: t.TempDir(), IsPrimary: true},
		{ID: "s", Label: "docs", Path: t.TempDir()},
	}
	testutil.FailErr(t, "seed folder", os.Mkdir(filepath.Join(roots[0].Path, "@docs"), 0o700))
	testutil.FailErr(t, "seed secondary", os.WriteFile(filepath.Join(roots[1].Path, "a"), []byte("secondary"), 0o600))
	mgr := workspace.NewManager(enginepaths.WorkerBranchesRootUnder(state), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	t.Cleanup(mgr.CloseRecovery)
	binding, _, err := mgr.CreateWorkerBranch(t.Context(), roots, "p", "job-label")
	testutil.FailErr(t, "create branch", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "settle worker", mgr.SettleBranchRuntime(context.WithoutCancel(t.Context()), binding.Root, nil).Report())
	})
	primary, err := projectroot.BranchDirForID("p")
	testutil.FailErr(t, "primary folder", err)
	other, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "secondary folder", err)
	testutil.FailErr(t, "add primary file", os.WriteFile(filepath.Join(binding.Root, primary, "@docs", "a"), []byte("primary"), 0o600))
	testutil.FailErr(t, "delete secondary file", os.Remove(filepath.Join(binding.Root, other, "a")))
	got, ok, err := workspace.BranchTreeChanges(t.Context(), state, binding.Root, roots)
	testutil.FailErr(t, "read changes", err)
	want := []workspacebaseline.Change{
		{RootID: "p", ScopeRel: "@docs/a", Path: "./@docs/a", Kind: workspacebaseline.ChangeCreated},
		{RootID: "s", ScopeRel: "a", Path: "@docs/a", Kind: workspacebaseline.ChangeDeleted},
	}
	if !ok || !slices.Equal(got, want) {
		t.Fatalf("changes = %+v ok=%v, want %+v", got, ok, want)
	}
	for _, entry := range want {
		comparison, ok, err := workspace.BranchPathChange(t.Context(), state, binding.Root, roots, entry.Path)
		if err != nil || !ok || comparison.Kind != entry.Kind {
			t.Fatalf("read %q: %+v ok=%v err=%v", entry.Path, comparison, ok, err)
		}
	}
}
