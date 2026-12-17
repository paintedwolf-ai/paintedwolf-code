//go:build darwin || linux

package sessions

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCredentialAnchoredListingAcrossAncestorSwap(t *testing.T) {
	for _, mode := range []string{"native", "eager-fstatat"} {
		t.Run(mode, func(t *testing.T) {
			files := credentialFilesFixture(t)
			base := attachCredentialRoot(t, files)
			sub := filepath.Join(base, "sub")
			other := t.TempDir()
			moved := filepath.Join(base, "moved")
			testutil.FailErr(t, "create protected directory", os.MkdirAll(filepath.Join(sub, "child"), 0o700))
			testutil.FailErr(t, "create outside file with same name", os.WriteFile(filepath.Join(other, "child"), nil, 0o600))
			testutil.FailErr(t, "seed outside candidate", os.WriteFile(filepath.Join(other, ".env"), []byte("TOKEN=outside-4242\n"), 0o600))
			testutil.FailErr(t, "seed original candidate", os.WriteFile(filepath.Join(sub, ".env"), []byte("TOKEN=inside-7676\n"), 0o600))

			anchor, err := openPinnedRootAnchor(descriptors.Process(), base)
			if err != nil {
				t.Fatalf("missing pinned root: %v", err)
			}
			t.Cleanup(anchor.releaseOwner)
			root := newCredentialRoot(db.ProjectRoots{ID: "r1", ProjectID: "proj-1", Path: base}, anchor, repochange.PhysicalKey(base), nil)
			parent, err := os.OpenRoot(sub)
			testutil.FailErr(t, "open original subtree", err)
			defer func() { _ = parent.Close() }()
			listing, info, err := openVerifiedDir(parent, nil)
			testutil.FailErr(t, "open directory for listing", err)
			defer func() { _ = listing.Close() }()
			testutil.FailErr(t, "move original", os.Rename(sub, moved))
			testutil.FailErr(t, "replace with outside symlink", os.Symlink(other, sub))

			// Root.Open takes the same descriptor-relative metadata branch
			// as unknown d_type for every entry, even on native filesystems.
			before := descriptors.Process().Snapshot().ByClass[descriptors.Scan]
			if mode == "native" {
				original := listing
				listing = listingHandle(original)
				if listing == original {
					t.Fatal("native listing unavailable")
				}
				if _, err := original.Stat(); !errors.Is(err, os.ErrClosed) {
					t.Fatal("listing did not release the original handle")
				}
			} else if duplicateListing(listing, nil) != listing {
				t.Fatal("listing without descriptor capacity did not retain the anchored handle")
			}
			scanner := files.index.scanner()
			batch := scanner.newBatch(root, nil)
			children, err := scanner.streamAnchoredDirEntries(t.Context(), root, &walkDirectory{root: parent, listing: listing}, "sub", sub, batch, nil, map[string]bool{})
			testutil.FailErr(t, "stream swapped subtree", err)
			testutil.FailErr(t, "commit original observation", batch.commit())
			if len(children) != 1 || children[0].name != "child" {
				t.Fatal("directory classification did not preserve the protected subtree")
			}
			active := activeCredentialSecrets(files, "proj-1")
			if !active["inside-7676"] || active["outside-4242"] {
				t.Fatal("listing failed to confine credential reads")
			}
			var seeds []repochange.WatchDirectory
			err = scanner.seedAnchoredDirectory(t.Context(), root, info, sub, nil, &seeds, func() {})
			if !errors.Is(err, errCredentialIdentityMismatch) || len(seeds) != 0 {
				t.Fatal("accepted substituted directory for watch registration")
			}
			if got := descriptors.Process().Snapshot().ByClass[descriptors.Scan]; got != before {
				t.Fatalf("scan lease count changed from %d to %d", before, got)
			}
		})
	}
}
