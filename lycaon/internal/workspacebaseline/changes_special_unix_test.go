//go:build !windows

package workspacebaseline_test

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"golang.org/x/sys/unix"
)

// A file with no writer must not stall a comparison: a blocking open would wait
// for one forever. The cleanup releases a stalled open so a failure stays a failure.
func TestComparePathOfASpecialFileHasNoText(t *testing.T) {
	branch, reader := sealedBranch(t, map[string][]byte{"keep.txt": []byte("keep\n")})
	pipe := filepath.Join(branch, "pipe")
	testutil.FailErr(t, "mkfifo", unix.Mkfifo(pipe, 0o600))
	t.Cleanup(func() {
		if fd, err := unix.Open(pipe, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = unix.Close(fd)
		}
	})
	// A relative name keeps the socket path within the platform's length limit.
	t.Chdir(branch)
	listener, err := net.Listen("unix", "sock")
	testutil.FailErr(t, "listen", err)
	defer func() { _ = listener.Close() }()

	for _, path := range []string{"pipe", "sock"} {
		done := make(chan workspacebaseline.PathComparison, 1)
		go func() {
			got, err := reader.ComparePath(t.Context(), singleRoots(), branch, path)
			if err != nil {
				t.Errorf("compare %s: %v", path, err)
			}
			done <- got
		}()
		select {
		case got := <-done:
			if got.Kind != "" || got.Absent || got.HasAfter || got.After != "" {
				t.Fatalf("%s = %+v, want a present pipe or socket with no saved change", path, got)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("comparing %s did not return", path)
		}
	}
	if _, err := os.Lstat(pipe); err != nil {
		t.Fatalf("comparison disturbed the fifo: %v", err)
	}
}

// The tree walk leaves out a new pipe and records the file a pipe replaced.
func TestChangeSetCountsOnlyTheFileReplacedByAPipe(t *testing.T) {
	branch, reader := sealedBranch(t, map[string][]byte{"keep.txt": []byte("keep\n")})
	testutil.FailErr(t, "mkfifo", unix.Mkfifo(filepath.Join(branch, "pipe"), 0o600))
	kept := filepath.Join(branch, "keep.txt")
	testutil.FailErr(t, "remove", os.Remove(kept))
	testutil.FailErr(t, "replace with pipe", unix.Mkfifo(kept, 0600))
	changes, err := reader.ChangeSet(t.Context(), singleRoots(), branch)
	testutil.FailErr(t, "change set", err)
	if len(changes) != 1 || changes[0].Path != "keep.txt" || changes[0].Kind != workspacebaseline.ChangeDeleted || changes[0].FileType != 0 {
		t.Fatalf("changes = %+v, want the regular file deleted", changes)
	}
}
