//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMkdirAllSyncsExistingDirectoryChainOnRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	loc := Location{Root: root, Rel: filepath.Join("workers", "ws-1", "round-1")}

	failOnce := errors.New("simulated fsync failure")
	syncCalls := 0
	_, err := mkdirAllWithSync(loc, 0o700, func(int) error {
		syncCalls++
		if syncCalls == 2 {
			return failOnce
		}
		return nil
	})
	if !errors.Is(err, failOnce) {
		t.Fatalf("first mkdirAllWithSync err = %v, want %v", err, failOnce)
	}
	if _, statErr := os.Stat(filepath.Join(root, "workers", "ws-1")); statErr != nil {
		t.Fatalf("expected partially created dir to exist before retry: %v", statErr)
	}

	// Retry: existing directories must still be synced (3 parents + final dir = 4 syncs).
	retrySyncs := 0
	if _, err := mkdirAllWithSync(loc, 0o700, func(int) error {
		retrySyncs++
		return nil
	}); err != nil {
		t.Fatalf("retry mkdirAllWithSync err = %v", err)
	}
	if retrySyncs != 4 {
		t.Fatalf("retry sync count = %d, want 4 (every parent plus leaf)", retrySyncs)
	}

	// Even when the full path already exists, every directory in the chain is synced.
	allExistSyncs := 0
	if _, err := mkdirAllWithSync(loc, 0o700, func(int) error {
		allExistSyncs++
		return nil
	}); err != nil {
		t.Fatalf("all-exist mkdirAllWithSync err = %v", err)
	}
	if allExistSyncs != 4 {
		t.Fatalf("all-exist sync count = %d, want 4", allExistSyncs)
	}

	// Rel == "." also syncs the root directory itself.
	dotSyncs := 0
	if _, err := mkdirAllWithSync(Location{Root: root, Rel: "."}, 0o700, func(int) error {
		dotSyncs++
		return nil
	}); err != nil {
		t.Fatalf("dot mkdirAllWithSync err = %v", err)
	}
	if dotSyncs != 1 {
		t.Fatalf("dot sync count = %d, want 1", dotSyncs)
	}
}
