//go:build unix

package declindex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFormatRevisionKeyDistinguishesRenamedInodeWithSameStamp(t *testing.T) {
	rootDir := t.TempDir()
	target := filepath.Join(rootDir, "same.go")
	testutil.FailErr(t, "write original", os.WriteFile(target, []byte("DECL function BBBB\n"), 0o644))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat original", err)

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()
	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()

	origAnchored, err := lstatInRoot(osRoot, opener, "same.go")
	testutil.FailErr(t, "anchored lstat original", err)

	tmp := filepath.Join(rootDir, ".tmp_same")
	testutil.FailErr(t, "write tmp", os.WriteFile(tmp, []byte("DECL function CCCC\n"), 0o644))
	testutil.FailErr(t, "chtimes tmp", os.Chtimes(tmp, origInfo.ModTime(), origInfo.ModTime()))
	testutil.FailErr(t, "rename tmp over target", os.Rename(tmp, target))

	renamedInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat renamed", err)
	renamedAnchored, err := lstatInRoot(osRoot, opener, "same.go")
	testutil.FailErr(t, "anchored lstat renamed", err)

	sameStamp := FileStamp{
		Modified: origInfo.ModTime().UnixNano(),
		Changed:  origInfo.ModTime().UnixNano() + 4_500_000,
	}

	origKey := FormatRevisionKey(origInfo, sameStamp)
	origAnchoredKey := FormatRevisionKey(origAnchored, sameStamp)
	if origKey != origAnchoredKey {
		t.Fatalf("anchored FormatRevisionKey = %q, want %q", origAnchoredKey, origKey)
	}

	renamedKey := FormatRevisionKey(renamedInfo, sameStamp)
	renamedAnchoredKey := FormatRevisionKey(renamedAnchored, sameStamp)
	if renamedKey != renamedAnchoredKey {
		t.Fatalf("anchored renamed FormatRevisionKey = %q, want %q", renamedAnchoredKey, renamedKey)
	}

	if origKey == renamedKey {
		t.Fatalf("FormatRevisionKey collided across atomic rename with identical size/mtime/ctime/mode: %q", origKey)
	}

	prefix := CatalogMetaPrefix(origInfo.Size(), origInfo.ModTime())
	if !strings.HasPrefix(origKey, prefix) || !strings.HasPrefix(renamedKey, prefix) {
		t.Fatalf("FormatRevisionKey lost CatalogMetaPrefix %q: orig=%q renamed=%q", prefix, origKey, renamedKey)
	}
}
