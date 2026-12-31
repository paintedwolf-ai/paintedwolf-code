package blobcache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvictRespectsKeep(t *testing.T) {
	dir := t.TempDir()
	keepName := strings.Repeat("a", 64) + ".bin"
	dropName := strings.Repeat("b", 64) + ".bin"
	stayName := strings.Repeat("c", 64) + ".bin"

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	testutil.FailErr(t, "write retained entry", WriteFile(dir, keepName, make([]byte, 600), 10000, nil))
	testutil.FailErr(t, "set keep mtime", os.Chtimes(filepath.Join(dir, keepName), t0, t0))

	// Below-budget control: 600 + 300 = 900 <= 1000 retains both pinned and unpinned entries.
	testutil.FailErr(t, "write below-budget entry", WriteFile(dir, stayName, make([]byte, 300), 1000, func(name string) bool {
		return name == keepName
	}))
	testutil.FailErr(t, "set stay mtime", os.Chtimes(filepath.Join(dir, stayName), t0.Add(2*time.Minute), t0.Add(2*time.Minute)))
	if _, err := os.Stat(filepath.Join(dir, keepName)); err != nil {
		t.Fatalf("kept blob pruned below budget: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, stayName)); err != nil {
		t.Fatalf("unpinned blob pruned below budget: %v", err)
	}

	// Over-budget eviction: add an older unpinned 600B entry (total 1500 > 1000).
	// Evict must skip the oldest pinned keepName, remove dropName (total -> 900 <= 1000),
	// and retain stayName.
	testutil.FailErr(t, "write drop entry", os.WriteFile(filepath.Join(dir, dropName), make([]byte, 600), 0o600))
	testutil.FailErr(t, "set drop mtime", os.Chtimes(filepath.Join(dir, dropName), t0.Add(time.Minute), t0.Add(time.Minute)))
	Evict(dir, 1000, func(name string) bool {
		return name == keepName
	})

	if _, err := os.Stat(filepath.Join(dir, keepName)); err != nil {
		t.Fatalf("kept blob was pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, dropName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("eligible blob was not evicted: stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, stayName)); err != nil {
		t.Fatalf("below-budget unpinned blob was evicted: %v", err)
	}
}

func TestReplaceEntryMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.bin")
	if err := replaceEntry(dir, "x.bin", []byte("abc")); err != nil {
		testutil.FailErr(t, "replaceEntry failed", err)
	}
	info, err := os.Stat(path)
	testutil.FailErr(t, "stat path", err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v want 0600", info.Mode().Perm())
	}
}
