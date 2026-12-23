//go:build unix

package fspath

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinkCountUnix(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	orig := filepath.Join(dir, "orig.txt")
	link := filepath.Join(dir, "link.txt")
	testutil.FailErr(t, "write orig", os.WriteFile(orig, []byte("hello"), 0o600))

	info, err := os.Lstat(orig)
	testutil.FailErr(t, "lstat orig", err)
	if got := LinkCount(info); got != 1 {
		t.Fatalf("LinkCount(orig) = %d, want 1", got)
	}

	testutil.FailErr(t, "hard-link orig", os.Link(orig, link))
	info, err = os.Lstat(orig)
	testutil.FailErr(t, "lstat hard-linked orig", err)
	if got := LinkCount(info); got != 2 {
		t.Fatalf("LinkCount(hard-linked orig) = %d, want 2", got)
	}

	testutil.FailErr(t, "unlink hardlink", os.Remove(link))
	info, err = os.Lstat(orig)
	testutil.FailErr(t, "lstat unlinked orig", err)
	if got := LinkCount(info); got != 1 {
		t.Fatalf("LinkCount(after unlink) = %d, want 1", got)
	}

	if got := LinkCount(nil); got != 1 {
		t.Fatalf("LinkCount(nil) = %d, want 1", got)
	}
}
