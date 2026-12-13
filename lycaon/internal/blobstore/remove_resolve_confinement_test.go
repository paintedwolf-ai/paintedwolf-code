package blobstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRemoveAtBeforeRejectsRaceReplacementAndParentRebinding(t *testing.T) {
	t.Run("recent replacement between stat and unlink", func(t *testing.T) {
		store := Store{Root: t.TempDir()}
		rel := "tool-output/result.txt"
		_, err := store.PutAt(t.Context(), rel, strings.NewReader("old"), bytebound.Materialization(64))
		testutil.FailErr(t, "put old body", err)
		abs := filepath.Join(store.Root, filepath.FromSlash(rel))
		oldTime := time.Now().Add(-2 * time.Minute)
		testutil.FailErr(t, "age old body", os.Chtimes(abs, oldTime, oldTime))

		prev := beforeRemoveAtBeforeCommit
		t.Cleanup(func() { beforeRemoveAtBeforeCommit = prev })
		beforeRemoveAtBeforeCommit = func() {
			_ = os.Remove(abs)
			_ = os.WriteFile(abs, []byte("fresh"), 0o600)
		}

		removed, err := store.RemoveAtBefore(rel, time.Now().Add(-time.Minute))
		testutil.FailErr(t, "RemoveAtBefore on raced replacement", err)
		if removed {
			t.Fatal("RemoveAtBefore removed freshly replaced entry")
		}
		got, err := os.ReadFile(abs)
		testutil.FailErr(t, "read surviving replacement", err)
		if string(got) != "fresh" {
			t.Fatalf("replacement content = %q, want %q", string(got), "fresh")
		}
	})

	t.Run("parent rebound to outside symlink", func(t *testing.T) {
		outside := t.TempDir()
		victim := filepath.Join(outside, "result.txt")
		testutil.FailErr(t, "seed outside victim", os.WriteFile(victim, []byte("untouched"), 0o600))
		oldTime := time.Now().Add(-2 * time.Minute)
		testutil.FailErr(t, "age outside victim", os.Chtimes(victim, oldTime, oldTime))

		store := Store{Root: t.TempDir()}
		rel := "tool-output/result.txt"
		_, err := store.PutAt(t.Context(), rel, strings.NewReader("old"), bytebound.Materialization(64))
		testutil.FailErr(t, "put old body", err)
		abs := filepath.Join(store.Root, filepath.FromSlash(rel))
		testutil.FailErr(t, "age old body", os.Chtimes(abs, oldTime, oldTime))

		prev := beforeRemoveAtBeforeCommit
		t.Cleanup(func() { beforeRemoveAtBeforeCommit = prev })
		beforeRemoveAtBeforeCommit = func() {
			parent := filepath.Join(store.Root, "tool-output")
			_ = os.RemoveAll(parent)
			_ = os.Symlink(outside, parent)
		}

		removed, err := store.RemoveAtBefore(rel, time.Now().Add(-time.Minute))
		if err == nil || removed {
			t.Fatalf("RemoveAtBefore = (%v, %v), want error after parent rebind", removed, err)
		}
		got, err := os.ReadFile(victim)
		testutil.FailErr(t, "read outside victim", err)
		if string(got) != "untouched" {
			t.Fatalf("outside victim modified: %q", string(got))
		}
	})

	t.Run("non-regular entries declined without unlinking fresh replacements", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "target.txt")
		testutil.FailErr(t, "seed target", os.WriteFile(outside, []byte("keep"), 0o600))

		store := Store{Root: t.TempDir()}
		dir := filepath.Join(store.Root, "tool-output")
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(dir, 0o700))

		// Symlink entry is declined before reaching fseffect.Remove.
		linkPath := filepath.Join(dir, "link.txt")
		testutil.FailErr(t, "create symlink", os.Symlink(outside, linkPath))
		hookCalled := false
		prev := beforeRemoveAtBeforeCommit
		t.Cleanup(func() { beforeRemoveAtBeforeCommit = prev })
		beforeRemoveAtBeforeCommit = func() {
			hookCalled = true
			_ = os.Remove(linkPath)
			_ = os.WriteFile(linkPath, []byte("fresh-regular"), 0o600)
		}

		removed, err := store.RemoveAtBefore("tool-output/link.txt", time.Now().Add(-time.Minute))
		if err == nil || removed {
			t.Fatalf("RemoveAtBefore(symlink) = (%v, %v), want error", removed, err)
		}
		if hookCalled {
			t.Fatal("RemoveAtBefore proceeded past non-regular rejection")
		}
		if _, lerr := os.Lstat(linkPath); lerr != nil {
			t.Fatalf("symlink entry was removed: %v", lerr)
		}

		// Directory entry is also declined.
		subDir := filepath.Join(dir, "subdir")
		testutil.FailErr(t, "mkdir subdir", os.MkdirAll(subDir, 0o700))
		removed, err = store.RemoveAtBefore("tool-output/subdir", time.Now().Add(-time.Minute))
		if err == nil || removed {
			t.Fatalf("RemoveAtBefore(dir) = (%v, %v), want error", removed, err)
		}
		if _, serr := os.Stat(subDir); serr != nil {
			t.Fatalf("directory entry was removed: %v", serr)
		}
	})
}

func TestResolveRejectsSymlinkEntries(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.bin")
	testutil.FailErr(t, "write outside file", os.WriteFile(outside, []byte("secret"), 0o600))

	store := Store{Root: t.TempDir(), Dir: "blobs"}
	id := strings.Repeat("a", 64)
	digestDir := filepath.Join(store.dataRoot(), id)
	testutil.FailErr(t, "mkdir digest dir", os.MkdirAll(digestDir, 0o700))
	testutil.FailErr(t, "plant symlink in digest dir", os.Symlink(outside, filepath.Join(digestDir, "evil.txt")))

	if _, err := store.Resolve(id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Resolve(symlink entry) = %v, want ErrNotFound", err)
	}

	outsideDigest := t.TempDir()
	testutil.FailErr(t, "write file in outside digest", os.WriteFile(filepath.Join(outsideDigest, "a.txt"), []byte("x"), 0o600))
	id2 := strings.Repeat("b", 64)
	testutil.FailErr(t, "plant symlink digest dir", os.Symlink(outsideDigest, filepath.Join(store.dataRoot(), id2)))

	if _, err := store.Resolve(id2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Resolve(symlink digest dir) = %v, want ErrNotFound", err)
	}
}
