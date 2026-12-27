//go:build !windows

package git

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestLocalStoreRejectsNamedPipesForFileAndFolder(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	store, err := openStore(root)
	testutil.FailErr(t, "open store", err)
	defer func() { _ = store.root.Close() }()

	filePipe := filepath.Join(root, ".git", "pipe-file")
	testutil.FailErr(t, "mkfifo file pipe", syscall.Mkfifo(filePipe, 0o600))
	if f, err := store.Open("pipe-file"); !errors.Is(err, fs.ErrPermission) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("Open(pipe-file) = %v, want permission refused", err)
	}

	dirPipe := filepath.Join(root, ".git", "pipe-dir")
	testutil.FailErr(t, "mkfifo dir pipe", syscall.Mkfifo(dirPipe, 0o600))
	if entries, err := store.ReadDir("pipe-dir"); err == nil {
		t.Fatalf("ReadDir(pipe-dir) succeeded with %d entries, want error", len(entries))
	}

	if _, err := os.Lstat(filePipe); err != nil {
		t.Fatalf("stat file pipe: %v", err)
	}
}
