//go:build unix

package pythonruntime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUnixScratchLeaseOrphanCollisionPreservesExistingLease(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ent := &countingDeterministicEntropy{}

	// Seed a lease-only orphan at slot 0 (no directory, only sibling .lease file).
	slot0 := scratchCandidatePath(root, 0, 0)
	orphanLease := slot0 + scratchLeaseSuffix
	if err := os.WriteFile(orphanLease, []byte("orphan-sentinel"), 0o600); err != nil {
		t.Fatalf("seed orphan lease: %v", err)
	}

	// Allocator skips slot 0 without touching the orphan lease, removes the empty
	// directory it tried at slot 0, and lands cleanly on slot 1.
	lease1, err := createLeasedScratchDir(root, ent)
	if err != nil {
		t.Fatalf("createLeasedScratchDir (slot 1): %v", err)
	}
	defer lease1.Release()
	if lease1.Dir() != scratchCandidatePath(root, 0, 1) {
		t.Fatalf("lease1.Dir() = %q, want slot 1", lease1.Dir())
	}
	if _, statErr := os.Stat(slot0); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed slot 0 dir to be removed, stat err=%v", statErr)
	}
	gotOrphan, err := os.ReadFile(orphanLease)
	if err != nil || string(gotOrphan) != "orphan-sentinel" {
		t.Fatalf("orphan lease altered: %q, %v", string(gotOrphan), err)
	}
	if err := os.WriteFile(filepath.Join(lease1.Dir(), "ok.txt"), []byte("ok"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if ent.reads != 0 {
		t.Fatalf("deterministic scratch naming consumed %d Entropy.Reader() calls, want 0", ent.reads)
	}
}

func TestUnixScratchLeaseReplacementAndStaleCleanupIsolation(t *testing.T) {
	t.Parallel()

	if n, err := cleanupStaleScratchPlatform(""); err != nil || n != 0 {
		t.Fatalf("cleanupStaleScratchPlatform(empty): n=%d err=%v", n, err)
	}
	if n, err := cleanupStaleScratchPlatform(filepath.Join(t.TempDir(), "missing")); err != nil || n != 0 {
		t.Fatalf("cleanupStaleScratchPlatform(missing): n=%d err=%v", n, err)
	}
	var nilLease *scratchLease
	if nilLease.Dir() != "" {
		t.Fatalf("nil lease Dir() = %q, want empty", nilLease.Dir())
	}
	nilLease.Release()

	root := t.TempDir()
	outside := t.TempDir()
	outsideSentinel := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(outsideSentinel, []byte("outside-intact"), 0o600); err != nil {
		t.Fatalf("seed outside sentinel: %v", err)
	}

	lease1, err := createLeasedScratchDir(root, &countingDeterministicEntropy{})
	if err != nil {
		t.Fatalf("createLeasedScratchDir(lease1): %v", err)
	}
	activeFile := filepath.Join(lease1.Dir(), "active.txt")
	if err := os.WriteFile(activeFile, []byte("live-data"), 0o600); err != nil {
		t.Fatalf("write active.txt: %v", err)
	}

	staleDir := filepath.Join(root, "pw-py-scratch-stale-orphan")
	if err := os.Mkdir(staleDir, 0o700); err != nil {
		t.Fatalf("mkdir stale orphan: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "leftover.txt"), []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale leftover: %v", err)
	}
	symlinkEntry := filepath.Join(root, "pw-py-scratch-symlink")
	if err := os.Symlink(outside, symlinkEntry); err != nil {
		t.Fatalf("symlink scratch entry: %v", err)
	}

	removed, err := cleanupStaleScratchPlatform(root)
	if err != nil || removed != 1 {
		t.Fatalf("cleanupStaleScratchPlatform: removed=%d err=%v, want removed=1 err=nil", removed, err)
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("stale orphan dir should be removed, stat err=%v", err)
	}
	if got, err := os.ReadFile(activeFile); err != nil || string(got) != "live-data" {
		t.Fatalf("active lease file altered: got=%q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(outsideSentinel); err != nil || string(got) != "outside-intact" {
		t.Fatalf("symlink target outside scratchRoot altered: got=%q err=%v", string(got), err)
	}

	// Releasing lease1 removes its directory and allows a clean replacement lease.
	oldDir := lease1.Dir()
	lease1.Release()
	lease1.Release()
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("released lease1 dir should be removed, stat err=%v", err)
	}
	lease2, err := createLeasedScratchDir(root, &countingDeterministicEntropy{})
	if err != nil {
		t.Fatalf("createLeasedScratchDir(lease2): %v", err)
	}
	defer lease2.Release()
	if _, err := os.Stat(filepath.Join(lease2.Dir(), "active.txt")); !os.IsNotExist(err) {
		t.Fatalf("replacement lease must be isolated from previous lease files, stat err=%v", err)
	}
}
