//go:build darwin || linux

package fseffect_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestApprovedCreationTraversesUnreadableParentDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0311 directory read restrictions")
	}
	base := t.TempDir()
	traversable := filepath.Join(base, "TemporaryItems")
	testutil.FailErr(t, "mkdir traversable", os.Mkdir(traversable, 0o755))
	t.Cleanup(func() { _ = os.Chmod(traversable, 0o755) })
	testutil.FailErr(t, "chmod 0311", os.Chmod(traversable, 0o311))

	parentID, err := fspath.EntryIdentity(traversable)
	testutil.FailErr(t, "parent identity", err)

	// Root itself is execute-and-write only (0311): MkdirApproved creates child.
	dirID, undoDir, err := fseffect.MkdirApproved(fseffect.Location{Root: traversable, Rel: "created-dir"}, parentID, 0o755)
	testutil.FailErr(t, "MkdirApproved under 0311 root", err)
	if dirID == "" {
		t.Fatal("MkdirApproved returned empty identity")
	}
	info, err := os.Stat(filepath.Join(traversable, "created-dir"))
	testutil.FailErr(t, "stat created dir", err)
	if !info.IsDir() {
		t.Fatalf("created-dir mode = %v, want directory", info.Mode())
	}

	// CreateApprovedFile directly under 0311 root also succeeds.
	fileID, undoFile, err := fseffect.CreateApprovedFile(fseffect.Location{Root: traversable, Rel: "created.txt"}, parentID, 0o600)
	testutil.FailErr(t, "CreateApprovedFile under 0311 root", err)
	if fileID == "" {
		t.Fatal("CreateApprovedFile returned empty identity")
	}
	undoFile()
	undoDir()

	// Intermediate 0311 directory along the path from base also works for MkdirApproved and MkdirAll.
	childID, _, err := fseffect.MkdirApproved(fseffect.Location{Root: base, Rel: filepath.Join("TemporaryItems", "nested")}, parentID, 0o755)
	testutil.FailErr(t, "MkdirApproved through intermediate 0311 dir", err)
	if childID == "" {
		t.Fatal("nested MkdirApproved returned empty identity")
	}
	created, err := fseffect.MkdirAll(fseffect.Location{Root: base, Rel: filepath.Join("TemporaryItems", "nested", "leaf")}, 0o755)
	testutil.FailErr(t, "MkdirAll through intermediate 0311 dir", err)
	if created != 1 {
		t.Fatalf("MkdirAll created = %d, want 1", created)
	}
}
