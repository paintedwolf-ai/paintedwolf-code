package pythonruntime

import (
	"os"
	"path/filepath"
	"testing"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func TestConfinedTempFSChecksEntryTypeOnRmdirAndUnlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "note.txt")
	emptyDir := filepath.Join(dir, "empty_folder")
	if err := os.WriteFile(filePath, []byte("keep me"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.Mkdir(emptyDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	fs, err := NewConfinedTempFS(dir, false, nil)
	if err != nil {
		t.Fatalf("NewConfinedTempFS: %v", err)
	}
	t.Cleanup(func() { _ = fs.Close() })

	// rmdir on a regular file must fail and leave the file intact.
	if errno := fs.Rmdir("note.txt"); errno != experimentalsys.ENOTDIR {
		t.Fatalf("Rmdir(file) errno = %v, want ENOTDIR", errno)
	}
	gotBytes, err := os.ReadFile(filePath)
	if err != nil || string(gotBytes) != "keep me" {
		t.Fatalf("file after failed Rmdir = (%q, %v), want (\"keep me\", nil)", gotBytes, err)
	}

	// unlink on an empty directory must fail and leave the folder intact.
	if errno := fs.Unlink("empty_folder"); errno != experimentalsys.EISDIR {
		t.Fatalf("Unlink(empty dir) errno = %v, want EISDIR", errno)
	}
	info, err := os.Stat(emptyDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("empty_folder after failed Unlink = (%v, %v), want existing dir", info, err)
	}

	// Matching operations still succeed.
	if errno := fs.Unlink("note.txt"); errno != 0 {
		t.Fatalf("Unlink(file) errno = %v, want 0", errno)
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatalf("file still exists after Unlink: %v", err)
	}
	if errno := fs.Rmdir("empty_folder"); errno != 0 {
		t.Fatalf("Rmdir(empty dir) errno = %v, want 0", errno)
	}
	if _, err := os.Stat(emptyDir); !os.IsNotExist(err) {
		t.Fatalf("empty_folder still exists after Rmdir: %v", err)
	}
}
