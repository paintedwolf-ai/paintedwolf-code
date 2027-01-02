//go:build darwin || linux

package workspace

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"golang.org/x/sys/unix"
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
			branch := filepath.Join(f.mgr.placement.branchRoot, "project", "job")
			testutil.FailErr(t, "prepare branch folder", os.MkdirAll(filepath.Dir(branch), 0700))
			for _, rebuild := range []bool{false, true} {
				seen = nil
				var decision workerplacement.Decision
				var err error
				if rebuild {
					decision, err = f.mgr.placement.placedBranchClonability(t.Context(), branch, sources)
				} else {
					decision, err = f.mgr.placement.decidePlacement(t.Context(), branch, sources, sources)
				}
				wantErr := test.secondErr
				want := []string{"a", "b"}
				if test.firstEmpty {
					want = want[1:]
					supported, probeErr := fileclone.SupportedAt(filepath.Dir(branch))
					testutil.FailErr(t, "check volume", probeErr)
					if !supported {
						want = nil
						wantErr = nil
					}
				}
				if !errors.Is(err, wantErr) || decision.Clonable || !slices.Equal(seen, want) {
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
	branch := filepath.Join(f.mgr.placement.branchRoot, "project", "job")
	sources := []projectroot.RootRef{{ID: "source", Path: filepath.Join(t.TempDir(), "absent")}}
	if _, err := f.mgr.placement.placedBranchClonability(t.Context(), branch, sources); !errors.Is(err, ErrBranchVolumeUnavailable) {
		t.Fatalf("missing branch and source: %v", err)
	}
	testutil.FailErr(t, "bring back branch", os.MkdirAll(filepath.Dir(branch), 0700))
	if _, err := f.mgr.placement.placedBranchClonability(t.Context(), branch, sources); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing project on rebuild: %v", err)
	}
	if _, err := f.mgr.placement.decidePlacement(t.Context(), branch, sources, sources); !errors.Is(err, layeredfs.ErrInvalidRoot) {
		t.Fatalf("missing new source: %v", err)
	}
	testutil.FailErr(t, "restore project", os.Mkdir(sources[0].Path, 0700))
	_, err := f.mgr.placement.placedBranchClonability(t.Context(), branch, sources)
	testutil.FailErr(t, "retry with restored project", err)
	sources[0].Path = data
	if _, err := f.mgr.placement.placedBranchClonability(t.Context(), branch, sources); !errors.Is(err, layeredfs.ErrInvalidRoot) {
		t.Fatalf("private data on rebuild: %v", err)
	}
}

func TestCloneSampleChecksKindBeforeAndAfterListing(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	testutil.FailErr(t, "seed outside file", os.WriteFile(outside, []byte("outside"), 0600))
	testutil.FailErr(t, "outside link", os.Symlink(outside, filepath.Join(root, "link")))
	testutil.FailErr(t, "dangling link", os.Symlink("missing", filepath.Join(root, "dangling")))
	testutil.FailErr(t, "create pipe", unix.Mkfifo(filepath.Join(root, "pipe"), 0600))
	// Use a short relative address even when temporary paths are long.
	t.Chdir(root)
	socket, err := net.Listen("unix", "sock")
	testutil.FailErr(t, "create socket", err)
	defer func() { _ = socket.Close() }()
	sample, _, err := adapter.FirstRegularFile(t.Context(), root, func(path string, _ os.DirEntry) (bool, error) {
		t.Fatalf("special entry offered as candidate: %s", path)
		return false, nil
	})
	if sample != "" || err != nil {
		t.Fatalf("special entries only: %q %v", sample, err)
	}
	path := filepath.Join(root, "file")
	testutil.FailErr(t, "seed candidate", os.WriteFile(path, []byte("inside"), 0600))
	sample, err = firstRegularFile(t.Context(), root, "")
	if sample != path || err != nil {
		t.Fatalf("regular sample: %q %v", sample, err)
	}
	tree, err := fseffect.OpenReadRoot(root)
	testutil.FailErr(t, "hold source", err)
	defer func() { _ = tree.Close() }()
	swapped := false
	sample, _, err = adapter.FirstRegularFile(t.Context(), root, func(name string, _ os.DirEntry) (bool, error) {
		testutil.FailErr(t, "remove candidate", os.Remove(name))
		testutil.FailErr(t, "substitute pipe", unix.Mkfifo(name, 0600))
		swapped = true
		return readableSample(tree, filepath.Base(name))
	})
	if !swapped || sample != "" || err != nil {
		t.Fatalf("swapped sample: %q %v swapped=%v", sample, err, swapped)
	}
}
