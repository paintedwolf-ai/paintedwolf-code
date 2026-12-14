package sourcesnapshot

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHashFileAndReadLiveVerifiedConfineSymlinksAndValidateBeforeRead(t *testing.T) {
	rootDir := t.TempDir()
	outsideDir := t.TempDir()

	outsideFile := filepath.Join(outsideDir, "secret.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideFile, []byte("outside-secret"), 0o600))

	goodPath := filepath.Join(rootDir, "good.txt")
	content := []byte("verified-content")
	testutil.FailErr(t, "write good file", os.WriteFile(goodPath, content, 0o600))
	goodInfo, err := os.Lstat(goodPath)
	testutil.FailErr(t, "lstat good file", err)

	// Positive: hashFile and readLiveVerified succeed for a confined regular file.
	obs, err := hashFile(t.Context(), rootDir, "good.txt", goodInfo)
	testutil.FailErr(t, "hashFile regular", err)
	if obs.SHA256 != sourceblob.ContentSHA(content) {
		t.Fatalf("hashFile SHA256 = %q want %q", obs.SHA256, sourceblob.ContentSHA(content))
	}

	entry := Entry{
		RootPath:   rootDir,
		Path:       "good.txt",
		SHA256:     obs.SHA256,
		Size:       goodInfo.Size(),
		Mode:       uint32(goodInfo.Mode()),
		ModifiedNS: goodInfo.ModTime().UnixNano(),
	}
	got, err := readLiveVerified(t.Context(), entry)
	testutil.FailErr(t, "readLiveVerified regular", err)
	if string(got) != string(content) {
		t.Fatalf("readLiveVerified = %q want %q", got, content)
	}

	// Negative 1: leaf symlink to external file is refused by both hashFile and readLiveVerified.
	testutil.FailErr(t, "symlink file", os.Symlink(outsideFile, filepath.Join(rootDir, "link.txt")))
	outsideInfo, err := os.Lstat(outsideFile)
	testutil.FailErr(t, "lstat outside file", err)
	if _, err := hashFile(t.Context(), rootDir, "link.txt", outsideInfo); err == nil {
		t.Fatal("hashFile followed leaf symlink")
	}
	linkEntry := Entry{
		RootPath:   rootDir,
		Path:       "link.txt",
		SHA256:     sourceblob.ContentSHA([]byte("outside-secret")),
		Size:       outsideInfo.Size(),
		Mode:       uint32(outsideInfo.Mode()),
		ModifiedNS: outsideInfo.ModTime().UnixNano(),
	}
	if _, err := readLiveVerified(t.Context(), linkEntry); err == nil {
		t.Fatal("readLiveVerified followed leaf symlink")
	}

	// Negative 2: symlinked parent directory escaping rootDir is refused by both.
	testutil.FailErr(t, "symlink dir", os.Symlink(outsideDir, filepath.Join(rootDir, "escape")))
	if _, err := hashFile(t.Context(), rootDir, "escape/secret.txt", outsideInfo); err == nil {
		t.Fatal("hashFile followed symlinked parent directory")
	}
	escapeEntry := linkEntry
	escapeEntry.Path = "escape/secret.txt"
	if _, err := readLiveVerified(t.Context(), escapeEntry); err == nil {
		t.Fatal("readLiveVerified followed symlinked parent directory")
	}

	// Negative 3: concurrent replacement/size mismatch detected before reading (errChanged).
	testutil.FailErr(t, "replace good file", os.WriteFile(goodPath, []byte("mutated-content-longer"), 0o600))
	if _, err := hashFile(t.Context(), rootDir, "good.txt", goodInfo); !errors.Is(err, errChanged) {
		t.Fatalf("hashFile mutated err = %v want errChanged", err)
	}
	if _, err := readLiveVerified(t.Context(), entry); !errors.Is(err, errChanged) {
		t.Fatalf("readLiveVerified mutated err = %v want errChanged", err)
	}
}
