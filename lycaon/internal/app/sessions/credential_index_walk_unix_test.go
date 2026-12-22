//go:build darwin || linux

package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCI03WalkDirectoryAdmission(t *testing.T) {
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
			anchor := openPinnedRootAnchor(base)
			if anchor == nil {
				t.Fatal("no pinned root")
			}
			t.Cleanup(anchor.releaseOwner)
			root := newCredentialRoot(db.ProjectRoots{ID: "r1", ProjectID: "proj-1", Path: base}, anchor, repochange.PhysicalKey(base))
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
			scanner.onAnchoredHook = func(stage, rel string) {
				if stage != "before_list" || rel != "tree/nested" {
					return
				}
				switch mode {
				case "cancel":
					cancel()
				case "replace-before-use":
					dir := filepath.Join(base, rel)
					testutil.FailErr(t, "move listed directory", os.Rename(dir, dir+"-moved"))
					testutil.FailErr(t, "replace directory", os.Mkdir(dir, 0700))
					testutil.FailErr(t, "write replacement", os.WriteFile(filepath.Join(dir, ".env"), []byte("TOKEN=replaced-44444\n"), 0600))
				}
			}
			stats := new(credentialStepStats)
			err := scanner.refresh(ctx, root, []string{"."}, stats)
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

func TestCI03WalkChildSubstitution(t *testing.T) {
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
			dir, err := openWalkDirectory(root, parent, "leaf", func(_, _ string) {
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
			})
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
