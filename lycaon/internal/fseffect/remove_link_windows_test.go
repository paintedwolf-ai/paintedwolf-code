//go:build windows

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func windowsLinkDigestHex(target string) string {
	sum := sha256.Sum256([]byte(target))
	return hex.EncodeToString(sum[:])
}

func requireWindowsSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink creation unavailable on this Windows host: %v", err)
	}
}

func TestWindowsConditionalLinkRemoveMatchesReadlinkAndPreservesStaleReplacement(t *testing.T) {
	root := t.TempDir()
	targetPath := filepath.Join(root, "target.txt")
	testutil.FailErr(t, "seed target", os.WriteFile(targetPath, []byte("keep-target"), 0o600))

	// 1. Matching relative symlink is removed without affecting its target.
	relLink := filepath.Join(root, "rel.txt")
	requireWindowsSymlink(t, "target.txt", relLink)
	observedRel, err := os.Readlink(relLink)
	testutil.FailErr(t, "readlink rel", err)
	testutil.FailErr(t, "remove matching rel link", Remove(RemoveRequest{
		Location:   Location{Root: root, Rel: "rel.txt"},
		LinkSHA256: windowsLinkDigestHex(observedRel),
	}))
	if _, statErr := os.Lstat(relLink); !os.IsNotExist(statErr) {
		t.Fatalf("rel link still exists: %v", statErr)
	}
	gotTarget, readErr := os.ReadFile(targetPath)
	testutil.FailErr(t, "read target", readErr)
	if string(gotTarget) != "keep-target" {
		t.Fatalf("target modified: %q", gotTarget)
	}

	// 2. Matching absolute symlink uses normalized SubstituteName matching os.Readlink.
	absLink := filepath.Join(root, "abs.txt")
	requireWindowsSymlink(t, targetPath, absLink)
	observedAbs, err := os.Readlink(absLink)
	testutil.FailErr(t, "readlink abs", err)
	testutil.FailErr(t, "remove matching abs link", Remove(RemoveRequest{
		Location:   Location{Root: root, Rel: "abs.txt"},
		LinkSHA256: windowsLinkDigestHex(observedAbs),
	}))
	if _, statErr := os.Lstat(absLink); !os.IsNotExist(statErr) {
		t.Fatalf("abs link still exists: %v", statErr)
	}

	// 3. Regular file replacing an approved link survives with conflict.
	stalePath := filepath.Join(root, "stale.txt")
	testutil.FailErr(t, "seed replacement file", os.WriteFile(stalePath, []byte("replacement"), 0o600))
	if err := Remove(RemoveRequest{
		Location:   Location{Root: root, Rel: "stale.txt"},
		LinkSHA256: windowsLinkDigestHex("target.txt"),
	}); err == nil || !strings.Contains(err.Error(), "symbolic link changed before removal") {
		t.Fatalf("stale regular replacement err = %v, want conflict", err)
	}
	gotStale, err := os.ReadFile(stalePath)
	testutil.FailErr(t, "read stale replacement", err)
	if string(gotStale) != "replacement" {
		t.Fatalf("replacement modified: %q", gotStale)
	}

	// 4. Changed symlink target survives with conflict.
	changedLink := filepath.Join(root, "changed.txt")
	requireWindowsSymlink(t, "other.txt", changedLink)
	if err := Remove(RemoveRequest{
		Location:   Location{Root: root, Rel: "changed.txt"},
		LinkSHA256: windowsLinkDigestHex("target.txt"),
	}); err == nil || !strings.Contains(err.Error(), "symbolic link changed before removal") {
		t.Fatalf("changed link err = %v, want conflict", err)
	}
	gotChanged, err := os.Readlink(changedLink)
	testutil.FailErr(t, "readlink changed", err)
	if gotChanged != "other.txt" {
		t.Fatalf("changed link = %q, want other.txt", gotChanged)
	}
}
