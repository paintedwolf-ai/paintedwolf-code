//go:build darwin || linux

package workerplacement

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReserveRefusesAFolderThatIsNotPrivateAndWritesNothing(t *testing.T) {
	cases := map[string]func(t *testing.T, path string){
		"open to others": func(t *testing.T, path string) {
			testutil.FailErr(t, "mkdir", os.Mkdir(path, 0o700))
			testutil.FailErr(t, "chmod", os.Chmod(path, 0o777))
		},
		"group access": func(t *testing.T, path string) {
			testutil.FailErr(t, "mkdir", os.Mkdir(path, 0o700))
			testutil.FailErr(t, "chmod", os.Chmod(path, 0o750))
		},
		"link to a directory": func(t *testing.T, path string) {
			testutil.FailErr(t, "link", os.Symlink(t.TempDir(), path))
		},
		"a file": func(t *testing.T, path string) {
			testutil.FailErr(t, "write", os.WriteFile(path, nil, 0o600))
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
			arrange(t, path)
			_, err := reserve(t.Context(), testRequest(state, "job"), path, KindOutsideRoots)
			if !errors.Is(err, ErrFolderNotPrivate) {
				t.Fatalf("reserve err = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(path, markerFileName)); err == nil {
				t.Fatal("a marker was written into the folder")
			}
			if _, err := os.Lstat(registryPath(state)); !os.IsNotExist(err) {
				t.Fatalf("the refused folder reached the registry: %v", err)
			}
		})
	}
}

func TestOpenPrivateFolderRefusesOtherUID(t *testing.T) {
	path := t.TempDir()
	testutil.FailErr(t, "chmod", os.Chmod(path, 0o700))
	fd, err := openPrivateFolder(path, os.Geteuid()+1)
	if !errors.Is(err, ErrFolderNotPrivate) || fd != nil {
		t.Fatalf("open private folder = %v, %v", fd, err)
	}
}

func TestForgedMarkerInAForeignFolderIsNotTrusted(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
	testutil.FailErr(t, "mkdir", os.Mkdir(path, 0o700))
	testutil.FailErr(t, "forge marker", writeMarker(openTestFolder(t, path), "forged", state))
	testutil.FailErr(t, "open the folder", os.Chmod(path, 0o777))
	_, err := reserve(t.Context(), testRequest(state, "job"), path, KindOutsideRoots)
	if !errors.Is(err, ErrFolderNotPrivate) {
		t.Fatalf("reserve err = %v", err)
	}
	if Reachable(Folder{ID: "forged", Path: path}) {
		t.Fatal("a folder open to others reads as reachable")
	}
	if _, err := readMarker(path); err == nil {
		t.Fatal("a folder open to others reads as present")
	}
}

func TestMarkerThatIsALinkIsNotFollowed(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
	testutil.FailErr(t, "mkdir", os.Mkdir(path, 0o700))
	target := filepath.Join(t.TempDir(), "elsewhere")
	testutil.FailErr(t, "write target", os.WriteFile(target, []byte(`{"format_version":1,"id":"forged"}`), 0o600))
	testutil.FailErr(t, "link marker", os.Symlink(target, filepath.Join(path, markerFileName)))
	if _, err := readMarker(path); err == nil {
		t.Fatal("read a marker through a link")
	}
}

func TestDecideTakesTheNotClonablePathForAFolderThatIsNotPrivate(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	source := filepath.Join(base, "source")
	testutil.FailErr(t, "mkdir", os.Mkdir(source, 0o700))
	state := filepath.Join(base, "state")
	testutil.FailErr(t, "mkdir", os.Mkdir(state, 0o700))
	volume, err := volumeOf(source)
	testutil.FailErr(t, "volume", err)
	decision, err := atVolumeRoot(context.Background(), Request{
		StateRoot: state, StateBranches: filepath.Join(state, "worker-branches"), ProjectKey: "k", JobID: "j",
		SourceRoots: []string{source}, AttachedRoots: []string{source},
		Probe: func(context.Context, string) (bool, error) { return true, nil },
	}, filepath.Join(state, "worker-branches"), Volume{ID: volume.ID, Root: plantedRoot(t, state)})
	testutil.FailErr(t, "decide", err)
	if decision.Clonable || decision.Reason != api.WorkspacePlacementFolderNotPrivate || decision.Folder != nil {
		t.Fatalf("decision = %+v", decision)
	}
}

// plantedRoot stands in for a volume root where someone planted the folder's name.
func plantedRoot(t *testing.T, state string) string {
	t.Helper()
	root := t.TempDir()
	planted := filepath.Join(root, enginepaths.WorkerPlacementDirName(os.Getuid(), state))
	testutil.FailErr(t, "plant", os.Mkdir(planted, 0o700))
	testutil.FailErr(t, "open", os.Chmod(planted, 0o777))
	return root
}

func TestPlacementSaveFailureCannotSelectAnotherAddress(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	state := t.TempDir()
	req := testRequest(state, "worker")
	req.Probe = func(context.Context, string) (bool, error) {
		t.Fatal("probe before a successful reservation")
		return false, nil
	}
	testutil.FailErr(t, "prepare lock directory", os.MkdirAll(filepath.Dir(lockPath(state)), 0o700))
	testutil.FailErr(t, "deny registry replacement", os.Chmod(state, 0o500))
	volume := Volume{Root: t.TempDir()}
	decision, err := atVolumeRoot(t.Context(), req, req.StateBranches, volume)
	testutil.FailErr(t, "restore state access", os.Chmod(state, 0o700))
	if !errors.Is(err, errReservation) || !errors.Is(err, os.ErrPermission) || decision.Base != "" {
		t.Fatalf("failed registry save yielded decision=%+v err=%v", decision, err)
	}
	if _, err := os.Lstat(filepath.Join(volume.Root, enginepaths.WorkerPlacementDirName(os.Getuid(), state))); !os.IsNotExist(err) {
		t.Errorf("created a folder before recording it: %v", err)
	}
	req.Probe = func(context.Context, string) (bool, error) { return true, nil }
	next, err := atVolumeRoot(t.Context(), req, req.StateBranches, volume)
	testutil.FailErr(t, "reserve after restoring access", err)
	if next.Folder == nil || !Reachable(*next.Folder) {
		t.Fatalf("retry failed to recover marker: %+v", next)
	}
}

func TestPlacementDirectoryRefusesFIFO(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "slot")
	testutil.FailErr(t, "create FIFO", syscall.Mkfifo(path, 0o600))
	// Let a regressed reader finish opening so the typed error proves
	// that the kernel rejected this component as a directory.
	peer, err := os.OpenFile(path, os.O_RDWR, 0)
	testutil.FailErr(t, "open FIFO peer", err)
	defer func() { _ = peer.Close() }()
	if root, err := openPrivateFolder(path, os.Geteuid()); root != nil || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("private FIFO: root=%v err=%v", root, err)
	}
	if child, err := fspath.OpenDirectory(openTestFolder(t, base), "slot", nil); child != nil || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("child FIFO: root=%v err=%v", child, err)
	}
}

func TestPlacementPrivateRecords(t *testing.T) {
	for _, kind := range []string{"absent", "dangling", "pipe"} {
		t.Run("marker/"+kind, func(t *testing.T) {
			folder := placedFolder(t, t.TempDir(), "worker")
			path := filepath.Join(folder.Path, markerFileName)
			replaceRecord(t, path, kind)
			_, err := readMarker(folder.Path)
			if err == nil || errors.Is(err, os.ErrNotExist) != (kind == "absent") {
				t.Fatalf("marker %s: %v", kind, err)
			}
			if Reachable(folder) {
				t.Fatal("invalid marker proved ownership")
			}
		})
		for name := range exclusionFiles() {
			t.Run(name+"/"+kind, func(t *testing.T) {
				folder := placedFolder(t, t.TempDir(), "worker")
				path := filepath.Join(folder.Path, name)
				replaceRecord(t, path, kind)
				err := removeUnusedFolder(folder)
				if kind == "absent" {
					testutil.FailErr(t, "release without exclusion", err)
					if _, err := os.Lstat(folder.Path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("empty folder remains: %v", err)
					}
					return
				}
				if err == nil || !Reachable(folder) {
					t.Fatalf("unsafe release of %s: %v", kind, err)
				}
				if _, err := os.Lstat(path); err != nil {
					t.Fatalf("lost exclusion replacement: %v", err)
				}
			})
		}
	}
}

func replaceRecord(t *testing.T, path, kind string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove private record: %v", err)
	}
	switch kind {
	case "dangling":
		testutil.FailErr(t, "link private record", os.Symlink("missing", path))
	case "pipe":
		testutil.FailErr(t, "create FIFO", syscall.Mkfifo(path, 0o600))
	}
}
