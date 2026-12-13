//go:build unix

package pythonruntime

import (
	"os"
	"path/filepath"
	"testing"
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
		t.Fatal(err)
	}
	if ent.reads != 0 {
		t.Fatalf("deterministic scratch naming consumed %d Entropy.Reader() calls, want 0", ent.reads)
	}
}
