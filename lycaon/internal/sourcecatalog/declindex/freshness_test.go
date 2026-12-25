package declindex

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Atomic rename replacement with identical size and preserved timestamps must
// still produce a distinct FormatRevisionKey via device and inode identity.
func TestFormatRevisionKeyDistinguishesSameSizeSameMtimeReplacement(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.go")
	testutil.FailErr(t, "write original", os.WriteFile(target, []byte("package AAAA\n"), 0o600))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat original", err)

	// Keep the original inode alive in another link so the replacement cannot
	// reuse the same inode number.
	keep := filepath.Join(dir, "keep.go")
	testutil.FailErr(t, "hardlink original", os.Link(target, keep))

	repl := filepath.Join(dir, "repl.go")
	testutil.FailErr(t, "write replacement", os.WriteFile(repl, []byte("package BBBB\n"), 0o600))
	testutil.FailErr(t, "preserve mtime", os.Chtimes(repl, origInfo.ModTime(), origInfo.ModTime()))
	testutil.FailErr(t, "rename replacement", os.Rename(repl, target))

	newInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat replacement", err)

	// Pass the exact same FileStamp (simulating a same-tick ctime collision) so
	// only dev:ino distinguishes the two files.
	sameStamp := FileStamp{Modified: origInfo.ModTime().UnixNano(), Changed: origInfo.ModTime().UnixNano()}
	origKey := FormatRevisionKey(origInfo, sameStamp)
	newKey := FormatRevisionKey(newInfo, sameStamp)
	if origKey == newKey {
		t.Fatalf("FormatRevisionKey collided across rename replacement: both %q", origKey)
	}
}

// If a file is overwritten in place with identical size and timestamps between
// scanOneFile and recheckFileBeforePublish, the bounded content digest check
// rejects publication as concurrent_modification instead of storing stale rows.
func TestRecheckFileBeforePublishRejectsSameMetadataContentEdit(t *testing.T) {
	rootDir := t.TempDir()
	target := filepath.Join(rootDir, "a.go")
	testutil.FailErr(t, "write original", os.WriteFile(target, []byte("DECL function AlphaOne\n"), 0o600))
	origInfo, err := os.Lstat(target)
	testutil.FailErr(t, "lstat original", err)

	osRoot, err := os.OpenRoot(rootDir)
	testutil.FailErr(t, "open root", err)
	defer func() { _ = osRoot.Close() }()
	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()

	// Use a fixed stamp callback so metadata checks alone cannot detect a
	// same-size, same-tick in-place overwrite.
	fixedStamp := func(info os.FileInfo) FileStamp {
		return FileStamp{Modified: origInfo.ModTime().UnixNano(), Changed: origInfo.ModTime().UnixNano()}
	}
	u := scanOneFile(context.Background(), osRoot, opener, DiscoveredFile{Path: "a.go"}, stubWatchExtractor{}, fixedStamp, 1, 1, maxDeclarationFileBytes)
	if u.state != DeclarationStateComplete && u.state != DeclarationStateEmpty {
		t.Fatalf("scanOneFile state = %q err=%q", u.state, u.errorMsg)
	}

	// Overwrite in place with the exact same byte length and preserved mtime.
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	testutil.FailErr(t, "open in-place", err)
	_, err = f.WriteString("DECL function BravoTwo\n")
	closeErr := f.Close()
	testutil.FailErr(t, "write in-place", err)
	testutil.FailErr(t, "close in-place", closeErr)
	testutil.FailErr(t, "preserve mtime", os.Chtimes(target, origInfo.ModTime(), origInfo.ModTime()))

	reason, recErr := recheckFileBeforePublish(osRoot, opener, u, fixedStamp)
	if reason != ReasonConcurrentModification || recErr == nil {
		t.Fatalf("recheckFileBeforePublish = (%q, %v), want (%q, non-nil)", reason, recErr, ReasonConcurrentModification)
	}
}
