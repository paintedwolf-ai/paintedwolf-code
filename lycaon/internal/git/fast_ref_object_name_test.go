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

	commonDir := t.TempDir()
	packed := "abcdef1 refs/heads/damaged\n" + sha1 + " refs/heads/main\n"
	if err := os.WriteFile(filepath.Join(commonDir, "packed-refs"), []byte(packed), 0o600); err != nil {
		t.Fatalf("write packed-refs: %v", err)
	}
	if got, err := resolvePackedRef(commonDir, "refs/heads/damaged"); err == nil {
		t.Fatalf("resolvePackedRef accepted abbreviated 7-char ref: %q", got)
	}
	got, err := resolvePackedRef(commonDir, "refs/heads/main")
	if err != nil || got != sha1 {
		t.Fatalf("resolvePackedRef(main) = (%q, %v), want (%q, nil)", got, err, sha1)
	}
}
