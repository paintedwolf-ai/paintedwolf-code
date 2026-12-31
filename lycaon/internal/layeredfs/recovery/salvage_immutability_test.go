package recovery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRetainRegularFileIsolatesCancelledWorkFromLaterSourceMutation(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "work.txt")
	staging := filepath.Join(tmp, "staging")
	testutil.FailErr(t, "write src", os.WriteFile(src, []byte("cancelled-snapshot\n"), 0o640))
	info, err := os.Lstat(src)
	testutil.FailErr(t, "lstat src", err)

	_, _, err = retainRegularFile(&Coordinator{}, &copyRoom{unknown: true}, src, staging, "work.txt", info)
	testutil.FailErr(t, "retainRegularFile", err)

	// Mutating the live working file in place must NOT mutate the retained record in staging.
	testutil.FailErr(t, "overwrite src in place", os.WriteFile(src, []byte("mutated-after-cancel\n"), 0o640))

	retainedPath := filepath.Join(staging, "work.txt")
	got, err := os.ReadFile(retainedPath)
	testutil.FailErr(t, "read retained file", err)
	if string(got) != "cancelled-snapshot\n" {
		t.Fatalf("retained record changed after source mutation: got %q, want %q", string(got), "cancelled-snapshot\n")
	}
	srcInfo, err := os.Stat(src)
	testutil.FailErr(t, "stat src", err)
	retInfo, err := os.Stat(retainedPath)
	testutil.FailErr(t, "stat retained", err)
	if os.SameFile(srcInfo, retInfo) {
		t.Fatal("retained record shares inode with live source file")
	}
}
