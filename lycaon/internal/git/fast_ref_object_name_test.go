package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoredRefRequiresFullObjectName(t *testing.T) {
	t.Parallel()

	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("b", 64)
	if !isObjectName(sha1) {
		t.Fatalf("isObjectName(%q) = false, want true", sha1)
	}
	if !isObjectName(sha256) {
		t.Fatalf("isObjectName(%q) = false, want true", sha256)
	}
	for _, short := range []string{"abcdef1", strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("b", 63)} {
		if isObjectName(short) {
			t.Fatalf("isObjectName(%q) (len %d) = true, want false for stored refs", short, len(short))
		}
	}

	// Damaged packed-refs file must return an error.
	damagedDir := t.TempDir()
	damagedPacked := "abcdef1 refs/heads/damaged\n" + sha1 + " refs/heads/main\n"
	if err := os.WriteFile(filepath.Join(damagedDir, "packed-refs"), []byte(damagedPacked), 0o600); err != nil {
		t.Fatalf("write damaged packed-refs: %v", err)
	}
	if got, err := resolvePackedRef(damagedDir, "refs/heads/damaged"); err == nil {
		t.Fatalf("resolvePackedRef accepted abbreviated 7-char ref: %q", got)
	}

	// Clean packed-refs file resolves valid 40-char ref.
	cleanDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cleanDir, "packed-refs"), []byte(sha1+" refs/heads/main\n"), 0o600); err != nil {
		t.Fatalf("write clean packed-refs: %v", err)
	}
	got, err := resolvePackedRef(cleanDir, "refs/heads/main")
	if err != nil || got != sha1 {
		t.Fatalf("resolvePackedRef(main) = (%q, %v), want (%q, nil)", got, err, sha1)
	}

	// Reject lengths 39, 41, and 63 in both stored refs and detached HEAD.
	for _, bad := range []string{strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("b", 63)} {
		badPackedDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(badPackedDir, "packed-refs"), []byte(bad+" refs/heads/bad\n"), 0o600); err != nil {
			t.Fatalf("write bad packed-refs: %v", err)
		}
		if got, err := resolvePackedRef(badPackedDir, "refs/heads/bad"); err == nil {
			t.Fatalf("resolvePackedRef accepted len=%d ref: %q", len(bad), got)
		}

		repoDir := t.TempDir()
		gitDir := filepath.Join(repoDir, ".git")
		if err := os.MkdirAll(gitDir, 0o700); err != nil {
			t.Fatalf("mkdir .git: %v", err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(bad+"\n"), 0o600); err != nil {
			t.Fatalf("write detached HEAD: %v", err)
		}
		if got, err := ReadHeadSHA(repoDir); err == nil {
			t.Fatalf("ReadHeadSHA accepted detached HEAD len=%d: %q", len(bad), got)
		}
	}
}
