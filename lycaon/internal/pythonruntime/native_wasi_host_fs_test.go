package pythonruntime

import (
	"os"
	"path/filepath"
	"testing"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostDirSysFSRenameUsesExistingScratchDirectories(t *testing.T) {
	root := t.TempDir()
	original := filepath.Join(root, "initial.txt")
	replacement := filepath.Join(root, "final.txt")
	testutil.FailErr(t, "write scratch file", os.WriteFile(original, []byte("new"), 0o600))
	testutil.FailErr(t, "write old file", os.WriteFile(replacement, []byte("old"), 0o600))

	writable := newHostDirSysFS(root, false)
	if errno := writable.Rename("initial.txt", "missing/final.txt"); errno != experimentalsys.ENOENT {
		t.Fatalf("rename into missing parent: got %v, want ENOENT", errno)
	}
	if errno := newHostDirSysFS(root, true).Rename("initial.txt", "final.txt"); errno != experimentalsys.EROFS {
		t.Fatalf("read-only rename: got %v, want EROFS", errno)
	}
	if errno := writable.Rename("initial.txt", "final.txt"); errno != 0 {
		t.Fatalf("rename over existing file: %v", errno)
	}
	contents, err := os.ReadFile(replacement)
	testutil.FailErr(t, "read renamed file", err)
	if string(contents) != "new" {
		t.Fatalf("renamed contents = %q, want new", contents)
	}
}
