package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWriteSettingsFileCreatesPrivateParentAndReplacesContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "settings.yaml")
	testutil.FailErr(t, "write initial settings", writeSettingsFile(path, []byte("value: one\n")))
	testutil.FailErr(t, "replace settings", writeSettingsFile(path, []byte("value: two\n")))

	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read replaced settings", err)
	if got := string(data); got != "value: two\n" {
		t.Fatalf("settings content = %q, want replacement", got)
	}
	info, err := os.Stat(path)
	testutil.FailErr(t, "stat settings", err)
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("settings mode = %o, want 600", got)
	}
	parentInfo, err := os.Stat(filepath.Dir(path))
	testutil.FailErr(t, "stat settings parent", err)
	if got := parentInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("settings parent mode = %o, want 700", got)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	testutil.FailErr(t, "read settings directory", err)
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		names := make([]string, len(entries))
		for i, entry := range entries {
			names[i] = entry.Name()
		}
		t.Fatalf("settings directory entries = %v, want only [%s]", names, filepath.Base(path))
	}
}

func TestReviewStorePutGlobalUsesConfiguredPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom", "review.yaml")
	store := &ReviewStore{
		globalPath: path,
	}
	testutil.FailErr(t, "put global review settings", store.PutGlobal(ReviewConfig{
		ReviewPaths: []ContentReviewRule{{Path: "docs/**"}},
	}))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("configured review path was not written: %v", err)
	}
}
