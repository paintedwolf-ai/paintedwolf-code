package project_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostDataDirLayout(t *testing.T) {
	base := t.TempDir()
	got := project.HostDataDir(base, "proj-1")
	want := filepath.Join(base, "projects", "proj-1")
	if got != want {
		t.Fatalf("HostDataDir = %q want %q", got, want)
	}
	if project.HostDataDir(base, "") != "" {
		t.Fatal("empty project id should yield empty dir")
	}
}

func TestEnsureAndReconcileHostDataDir(t *testing.T) {
	base := t.TempDir()
	dir, err := project.EnsureHostDataDir(base, "proj-wipe")
	testutil.FailErr(t, "ensure", err)
	marker := filepath.Join(dir, "tool-output", "a.txt")
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(marker), 0o700))
	testutil.FailErr(t, "write", os.WriteFile(marker, []byte("x"), 0o600))
	removed, err := project.ReconcileHostStorage(base, nil)
	testutil.FailErr(t, "reconcile retired host data", err)
	if removed != 1 {
		t.Fatalf("removed %d host trees, want 1", removed)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("host data dir still present: %v", err)
	}
}

func TestReconcileHostStorageKeepsOnlyLiveProjectTrees(t *testing.T) {
	base := t.TempDir()
	for _, rel := range []string{
		"projects/keep", "projects/orphan", "drafts/keep", "drafts/orphan",
	} {
		testutil.FailErr(t, "seed "+rel, os.MkdirAll(filepath.Join(base, rel), 0o700))
	}
	removed, err := project.ReconcileHostStorage(base, map[string]struct{}{"keep": {}})
	testutil.FailErr(t, "reconcile", err)
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	for _, rel := range []string{"projects/keep", "drafts/keep"} {
		if _, err := os.Stat(filepath.Join(base, rel)); err != nil {
			t.Fatalf("live tree %s removed: %v", rel, err)
		}
	}
	for _, rel := range []string{"projects/orphan", "drafts/orphan"} {
		if _, err := os.Stat(filepath.Join(base, rel)); !os.IsNotExist(err) {
			t.Fatalf("orphan tree %s survived: %v", rel, err)
		}
	}
}

func TestReconcileHostStoragePreservesLivePromotionRemovalConflicts(t *testing.T) {
	base := t.TempDir()
	for _, rel := range []string{
		"projects/keep",
		"projects/orphan",
		"drafts/keep",
		"drafts/orphan",
		"drafts/orphan.paintedwolf-promote-removal",
	} {
		testutil.FailErr(t, "seed "+rel, os.MkdirAll(filepath.Join(base, rel), 0o700))
	}
	collision := filepath.Join(base, "drafts", "keep.paintedwolf-promote-removal")
	testutil.FailErr(t, "seed live collision", os.WriteFile(collision, []byte("foreign collision"), 0o600))

	removed, err := project.ReconcileHostStorage(base, map[string]struct{}{"keep": {}})
	testutil.FailErr(t, "reconcile", err)
	if removed != 3 {
		t.Fatalf("removed = %d, want 3", removed)
	}
	if data, readErr := os.ReadFile(collision); readErr != nil || string(data) != "foreign collision" {
		t.Fatalf("live promotion removal collision = %q err=%v", data, readErr)
	}
	for _, rel := range []string{"projects/keep", "drafts/keep"} {
		if _, err := os.Lstat(filepath.Join(base, rel)); err != nil {
			t.Fatalf("live tree %s removed: %v", rel, err)
		}
	}
	for _, rel := range []string{"projects/orphan", "drafts/orphan", "drafts/orphan.paintedwolf-promote-removal"} {
		if _, err := os.Lstat(filepath.Join(base, rel)); !os.IsNotExist(err) {
			t.Fatalf("orphan tree %s survived: %v", rel, err)
		}
	}
}

func TestReconcileHostStoragePreservesPathKeyedScanDirs(t *testing.T) {
	base := t.TempDir()
	pathKeyed := project.PathKeyedHostDataDir(base, "/tmp/unregistered-workspace")
	scanPart := filepath.Join(pathKeyed, "scan-results", "scan-1", "chunks-v2", "0.json")
	testutil.FailErr(t, "mkdir path-keyed scan part", os.MkdirAll(filepath.Dir(scanPart), 0o700))
	testutil.FailErr(t, "write path-keyed scan part", os.WriteFile(scanPart, []byte(`{"ok":true}`), 0o600))

	orphanNonDigest := filepath.Join(base, "projects", "path-notadigest")
	testutil.FailErr(t, "mkdir orphan", os.MkdirAll(orphanNonDigest, 0o700))

	removed, err := project.ReconcileHostStorage(base, nil)
	testutil.FailErr(t, "reconcile host storage", err)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(scanPart); err != nil {
		t.Fatalf("path-keyed scan part was deleted by ReconcileHostStorage: %v", err)
	}
	if _, err := os.Stat(orphanNonDigest); !os.IsNotExist(err) {
		t.Fatalf("non-digest orphan %s survived: %v", orphanNonDigest, err)
	}
}
