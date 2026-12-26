package privategit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Git can install a split index after the caller has listed the repository files.
func TestSplitIndexPublishedAfterTheMetadataSurvey(t *testing.T) {
	source, copyDir := t.TempDir(), t.TempDir()
	file := filepath.Join(source, "file")
	testutil.FailErr(t, "write first version", os.WriteFile(file, []byte("base"), 0o600))
	gittest.InitCommit(t, source, "base")
	gittest.Init(t, copyDir)
	open := func(dir string) *os.Root {
		root, err := os.OpenRoot(filepath.Join(dir, ".git"))
		testutil.FailErr(t, "open repository", err)
		t.Cleanup(func() { _ = root.Close() })
		return root
	}
	from, to := open(source), open(copyDir)
	state := func(dir string) string { return gittest.Run(t, dir, "ls-files", "--stage") }
	before := state(source)
	names, locked, err := readDirEntryNamesFromRoot(from, allowIncomplete)
	testutil.FailErr(t, "inspect source", err)
	if locked || !names["index"] {
		t.Fatal("expected an unlocked index")
	}
	testutil.FailErr(t, "write replacement", os.WriteFile(file, []byte("edit"), 0o600))
	gittest.Run(t, source, "add", "file")
	gittest.Run(t, source, "update-index", "--split-index")
	after := state(source)
	if before == after || gittest.Run(t, source, "rev-parse", "--shared-index-path") == "" {
		t.Fatal("expected a new staged version in a split index")
	}
	_, err = stageCapturedIndex(from, to, names["index"], allowIncomplete, indexCaptureHooks{})
	testutil.FailErr(t, "capture index", err)
	if got := state(copyDir); got != before && got != after {
		t.Fatalf("copied staged state %q, expected %q or %q", got, before, after)
	}
}
