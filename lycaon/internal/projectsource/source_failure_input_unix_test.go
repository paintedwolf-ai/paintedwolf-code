//go:build !windows

package projectsource

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFailedWriteReleasesObservationWithoutRestart(t *testing.T) {
	service, p, row := pendingObservationWrite(t, SourceMutationPrepared)
	path := filepath.Join(p.Roots[0].Path, "a.txt")
	testutil.FailErr(t, "restore prepared input", os.WriteFile(path, []byte("before"), 0600))
	testutil.FailErr(t, "deny parent writes", os.Chmod(p.Roots[0].Path, 0500))
	_, err := service.resume(t.Context(), row)
	testutil.FailErr(t, "restore parent mode", os.Chmod(p.Roots[0].Path, 0700))
	if err == nil || row.Status != SourceMutationFailed {
		t.Fatalf("failed effect retained observation scope: %s %v", row.Status, err)
	}
	testutil.FailErr(t, "external later write", os.WriteFile(path, []byte("outside later"), 0600))
	if count := observeMutationPaths(t, service, p, "a.txt"); count != 1 {
		t.Fatalf("failed effect suppressed external write: %d", count)
	}
}

func TestCreateProjectSourceFolderFollowsUmask(t *testing.T) {
	p, root := writeTestProject(t, nil)
	before := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(before) })

	rel, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
		Path: "private/nested",
		Kind: SourceEntryFolder,
	})
	testutil.FailErr(t, "create folder under umask 077", err)
	if rel != "private/nested" {
		t.Fatalf("path = %q", rel)
	}
	for _, dir := range []string{"private", "private/nested"} {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir)))
		testutil.FailErr(t, "stat "+dir, err)
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("%s mode = %04o, want 0700 under umask 077", dir, got)
		}
	}
}
