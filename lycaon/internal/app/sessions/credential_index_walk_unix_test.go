//go:build darwin || linux

package sessions

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCredentialWalkDirectoryAdmission(t *testing.T) {
	for _, mode := range []string{"native", "no-lease", "cancel", "replace-before-use"} {
		t.Run(mode, func(t *testing.T) {
			files := credentialFilesFixture(t)
			base := attachCredentialRoot(t, files)
			for _, name := range []string{"plain", "plain/.git", "tree/nested", "tree/.paintedwolf/recovery"} {
				testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Join(base, name), 0700))
			}
			for path, value := range map[string]string{"plain/ordinary": "ordinary", "plain/.git/.env": "metadata-11111", "tree/nested/.env": "wanted-22222", "tree/.paintedwolf/recovery/.env": "private-33333"} {
				testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(base, path), []byte("TOKEN="+value+"\n"), 0600))
			}
			anchor, err := openPinnedRootAnchor(descriptors.Process(), base)
			if err != nil {
				t.Fatalf("no pinned root: %v", err)
			}
			t.Cleanup(anchor.releaseOwner)
			root := newCredentialRoot(db.ProjectRoots{ID: "r1", ProjectID: "proj-1", Path: base}, anchor, repochange.PhysicalKey(base), nil)
			scanner := files.index.scanner()
			before := descriptors.Process().Snapshot().ByClass[descriptors.Scan]
			leases := 0
			scanner.leaseParent = func() *descriptors.Lease {
				leases++
				if mode == "no-lease" {
					return nil
				}
				lease := leaseWalkParent()
				if lease == nil {
					t.Fatal("missing parent lease")
				}
				return lease
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			listed := false
			readDir := scanner.fs.readDir
			scanner.fs.readDir = func(rel string, dir *os.File, n int) ([]fs.DirEntry, error) {
				if rel == "tree/nested" && !listed {
					listed = true
					listNested(t, mode, cancel, filepath.Join(base, rel))
				}
				return readDir(rel, dir, n)
			}
			stats := new(credentialStepStats)
			err = scanner.refresh(ctx, root, []string{"."}, stats)
			if got := descriptors.Process().Snapshot().ByClass[descriptors.Scan]; got != before {
				t.Fatalf("scan lease leak: %d to %d", before, got)
			}
			active := activeCredentialSecrets(files, "proj-1")
			if active["metadata-11111"] || active["private-33333"] || active["replaced-44444"] {
				t.Fatal("observed excluded or substituted file")
			}
			switch mode {
			case "cancel":
				if !errors.Is(err, context.Canceled) || stats.candidates.Load() != 0 {
					t.Fatalf("canceled enumeration: %v", err)
				}
			case "replace-before-use":
				if !errors.Is(err, errCredentialIdentityMismatch) || stats.candidates.Load() != 0 {
					t.Fatalf("substitution accepted: %v", err)
				}
			default:
				testutil.FailErr(t, "scan", err)
				if leases != 2 || stats.directories.Load() != 5 || stats.enumerations.Load() != 1 || stats.candidates.Load() != 1 || !active["wanted-22222"] {
					t.Fatalf("leases=%d directories=%d enumerations=%d candidates=%d", leases, stats.directories.Load(), stats.enumerations.Load(), stats.candidates.Load())
				}
			}
		})
	}
}

func TestCredentialWalkChildSubstitution(t *testing.T) {
	for _, mode := range []string{"fifo", "symlink", "directory", "leaf"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			path := filepath.Join(base, "leaf")
			moved := path + "-original"
			testutil.FailErr(t, "create leaf", os.Mkdir(path, 0700))
			root, err := os.OpenRoot(base)
			testutil.FailErr(t, "open root", err)
			defer func() { _ = root.Close() }()
			parent, _, err := openVerifiedDir(root, nil)
			testutil.FailErr(t, "open parent", err)
			defer func() { _ = parent.Close() }()
			walkFS := osCredentialWalkFS()
			openChild := walkFS.openChild
			walkFS.openChild = func(parent *os.Root, handle *os.File, name string) (*os.Root, *os.File, error) {
				substituteLeaf(t, mode, path, moved)
				return openChild(parent, handle, name)
			}
			dir, err := credentialScanner{fs: walkFS}.openWalkDirectory(root, parent, "leaf")
			defer dir.close()
			if mode == "leaf" {
				testutil.FailErr(t, "open leaf", err)
				if dir.root != nil || dir.listing == nil {
					t.Fatal("ordinary leaf required a second root")
				}
				return
			}
			if err == nil || dir.root != nil || dir.listing != nil {
				t.Fatal("accepted substituted directory")
			}
		})
	}
}

// listNested changes tree/nested once its listing is open.
func listNested(t *testing.T, mode string, cancel context.CancelFunc, dir string) {
	t.Helper()
	switch mode {
	case "cancel":
		cancel()
	case "replace-before-use":
		testutil.FailErr(t, "move listed directory", os.Rename(dir, dir+"-moved"))
		testutil.FailErr(t, "replace directory", os.Mkdir(dir, 0700))
		testutil.FailErr(t, "write replacement", os.WriteFile(filepath.Join(dir, ".env"), []byte("TOKEN=replaced-44444\n"), 0600))
	}
}

// substituteLeaf replaces the checked leaf directory before it is opened.
func substituteLeaf(t *testing.T, mode, path, moved string) {
	t.Helper()
	if mode == "leaf" {
		return
	}
	testutil.FailErr(t, "move leaf", os.Rename(path, moved))
	switch mode {
	case "fifo":
		testutil.FailErr(t, "create FIFO without writer", syscall.Mkfifo(path, 0600))
	case "symlink":
		testutil.FailErr(t, "link original identity", os.Symlink(moved, path))
	case "directory":
		testutil.FailErr(t, "replace directory", os.Mkdir(path, 0700))
	}
}
