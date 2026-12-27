//go:build darwin || linux

package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkerRootsSeparateDataFromDrafts(t *testing.T) {
	wider := t.TempDir()
	state := filepath.Join(wider, "host")
	t.Setenv(configdir.EnvConfigDir, state)
	data := filepath.Join(state, "projects", "sample")
	child := filepath.Join(data, "tool-output")
	alias := filepath.Join(wider, "alias")
	draft := enginepaths.DraftWorkspaceUnder(state, "sample")
	for _, dir := range []string{child, draft} {
		testutil.FailErr(t, "create root", os.MkdirAll(dir, 0700))
	}
	testutil.FailErr(t, "link to data", os.Symlink(data, alias))
	mgr := recoveryManagerAt(t, state)
	t.Cleanup(mgr.CloseRecovery)
	for _, tc := range []struct {
		name, dir string
		refuse    bool
	}{
		{"project", data, true}, {"child", child, true}, {"link", alias, true}, {"draft", draft, false}, {"wider", wider, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding, err := mgr.CreateWorkerWorkspace(t.Context(), tc.dir, "job-"+tc.name)
			if tc.refuse {
				if binding != nil || !errors.Is(err, layeredfs.ErrInvalidRoot) {
					t.Fatalf("binding=%+v err=%v", binding, err)
				}
				return
			}
			testutil.FailErr(t, "prepare working folder", err)
			testutil.FailErr(t, "release working folder", mgr.DestroyWorkerWorkspace(t.Context(), binding))
		})
	}
}

// Both the first placement and the repair of a placed branch have to
// establish that the second source can be copied too.
func TestPlacementUsesEverySource(t *testing.T) {
	failed := errors.New("probe failed")
	for _, test := range []struct {
		name       string
		firstEmpty bool
		secondErr  error
	}{{"second unsupported", false, nil}, {"second failed", false, failed}, {"first empty", true, failed}} {
		t.Run(test.name, func(t *testing.T) {
			first, second := t.TempDir(), t.TempDir()
			if !test.firstEmpty {
				writeTree(t, first, map[string]string{"a": "one"})
			}
			writeTree(t, second, map[string]string{"b": "two"})
			sources := []projectroot.RootRef{{ID: "one", Path: first}, {ID: "two", Path: second}}
			var seen []string
			f := newPlacementFixture(t, Filesystem{CloneFile: func(src, dst string) (bool, error) {
				seen = append(seen, filepath.Base(src))
				if filepath.Base(src) == "b" {
					return false, test.secondErr
				}
				return true, nil
			}})
			branch := filepath.Join(f.mgr.branchRoot, "project", "job")
			testutil.FailErr(t, "prepare branch folder", os.MkdirAll(filepath.Dir(branch), 0700))
			for _, rebuild := range []bool{false, true} {
				seen = nil
				var decision workerplacement.Decision
				var err error
				if rebuild {
					decision, err = f.mgr.placedBranchClonability(t.Context(), branch, sources)
				} else {
					decision, err = f.mgr.decidePlacement(t.Context(), branch, sources, sources)
				}
				want := []string{"a", "b"}
				if test.firstEmpty {
					want = want[1:]
				}
				if !errors.Is(err, test.secondErr) || decision.Clonable || !slices.Equal(seen, want) {
					t.Errorf("rebuild %v tested %v, got %+v, %v", rebuild, seen, decision, err)
				}
			}
		})
	}
}

func TestRebuildAdmitsSourcesOnlyAfterFindingBranchVolume(t *testing.T) {
	f := newPlacementFixture(t, Filesystem{})
	t.Setenv(configdir.EnvConfigDir, f.state)
	data := filepath.Join(f.state, "projects", "example")
	testutil.FailErr(t, "prepare data", os.MkdirAll(data, 0700))
	writeTree(t, data, map[string]string{"private": "data"})
	branch := filepath.Join(f.mgr.branchRoot, "project", "job")
	sources := []projectroot.RootRef{{ID: "source", Path: filepath.Join(t.TempDir(), "absent")}}
	if _, err := f.mgr.placedBranchClonability(t.Context(), branch, sources); !errors.Is(err, ErrBranchVolumeUnavailable) {
		t.Fatalf("missing branch and source: %v", err)
	}
	testutil.FailErr(t, "bring back branch", os.MkdirAll(filepath.Dir(branch), 0700))
	sources[0].Path = data
	if _, err := f.mgr.placedBranchClonability(t.Context(), branch, sources); !errors.Is(err, layeredfs.ErrInvalidRoot) {
		t.Fatalf("private data on rebuild: %v", err)
	}
}
