//go:build linux || darwin

package checkpoint

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestAncestorStillLandedComparesOnlyParentChangedFields(t *testing.T) {
	baseBody := []byte("base\n")
	parentBody := []byte("parent\n")
	baseSHA := sha256Hex(baseBody)
	parentSHA := sha256Hex(parentBody)
	path := layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}

	t.Run("sealed_parent_file_with_xattr_content_back_at_base", func(t *testing.T) {
		primary := t.TempDir()
		full := filepath.Join(primary, "a.txt")
		testutil.FailErr(t, "write base", os.WriteFile(full, baseBody, 0o644))
		testutil.FailErr(t, "set xattr", unix.Lsetxattr(full, "user.quarantine", []byte("downloaded"), 0))
		store, err := NewStore(filepath.Join(t.TempDir(), "store"))
		testutil.FailErr(t, "new store", err)
		promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: map[string]string{"primary": primary}, PrimaryRoot: "primary"})
		testutil.FailErr(t, "new promoter", err)

		anc := Manifest{
			Entries: []ManifestEntry{{
				Path: path,
				Kind: layeredfs.EntryRegular,
				Base: layeredfs.BaseCapture{
					Path: path, Kind: layeredfs.EntryRegular, Mode: 0o644, Size: int64(len(baseBody)), SHA256: baseSHA,
				},
				Final: layeredfs.ChangeFinalAttr{
					Mode: 0o644, Size: int64(len(parentBody)), SHA256: parentSHA,
				},
			}},
		}
		undone, _, err := promoter.ObserveUndonePathHistory([][]ManifestEntry{anc.Entries})
		testutil.FailErr(t, "observe undone path history", err)
		if _, ok := undone[path]; !ok {
			t.Fatal("expected sealed parent with content back at base and unrelated xattr to count as taken back")
		}
	})

	t.Run("content_back_at_base_and_permissions_changed_by_person", func(t *testing.T) {
		primary := t.TempDir()
		full := filepath.Join(primary, "a.txt")
		testutil.FailErr(t, "write base", os.WriteFile(full, baseBody, 0o644))
		testutil.FailErr(t, "chmod", os.Chmod(full, 0o755))
		store, err := NewStore(filepath.Join(t.TempDir(), "store"))
		testutil.FailErr(t, "new store", err)
		promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: map[string]string{"primary": primary}, PrimaryRoot: "primary"})
		testutil.FailErr(t, "new promoter", err)

		anc := Manifest{
			Entries: []ManifestEntry{{
				Path: path,
				Kind: layeredfs.EntryRegular,
				Base: layeredfs.BaseCapture{
					Path: path, Kind: layeredfs.EntryRegular, Mode: 0o644, Size: int64(len(baseBody)), SHA256: baseSHA,
				},
				Final: layeredfs.ChangeFinalAttr{
					Mode: 0o644, Size: int64(len(parentBody)), SHA256: parentSHA,
				},
			}},
		}
		undone, _, err := promoter.ObserveUndonePathHistory([][]ManifestEntry{anc.Entries})
		testutil.FailErr(t, "observe undone path history", err)
		if _, ok := undone[path]; !ok {
			t.Fatal("expected parent whose content is back at base to count as taken back even when person changed permissions")
		}
	})

	t.Run("parent_changed_only_one_xattr_reverted_with_new_xattr", func(t *testing.T) {
		primary := t.TempDir()
		full := filepath.Join(primary, "a.txt")
		testutil.FailErr(t, "write base", os.WriteFile(full, baseBody, 0o644))
		testutil.FailErr(t, "set reverted xattr", unix.Lsetxattr(full, "user.one", []byte("before"), 0))
		testutil.FailErr(t, "set new xattr", unix.Lsetxattr(full, "user.extra", []byte("added"), 0))
		store, err := NewStore(filepath.Join(t.TempDir(), "store"))
		testutil.FailErr(t, "new store", err)
		promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: map[string]string{"primary": primary}, PrimaryRoot: "primary"})
		testutil.FailErr(t, "new promoter", err)

		anc := Manifest{
			Entries: []ManifestEntry{{
				Path: path,
				Kind: layeredfs.EntryRegular,
				Base: layeredfs.BaseCapture{
					Path: path, Kind: layeredfs.EntryRegular, Mode: 0o644, Size: int64(len(baseBody)), SHA256: baseSHA,
					Xattrs: map[string][]byte{"user.one": []byte("before")},
				},
				Final: layeredfs.ChangeFinalAttr{
					Mode: 0o644, Size: int64(len(baseBody)), SHA256: baseSHA,
					Xattrs: map[string][]byte{"user.one": []byte("after")},
				},
			}},
		}
		undone, _, err := promoter.ObserveUndonePathHistory([][]ManifestEntry{anc.Entries})
		testutil.FailErr(t, "observe undone path history", err)
		if _, ok := undone[path]; !ok {
			t.Fatal("expected parent that changed only one xattr to count as taken back when that xattr matches base despite another xattr")
		}
	})
}
