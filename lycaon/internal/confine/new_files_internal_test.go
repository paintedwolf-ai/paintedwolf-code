package confine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Only a file that did not exist at the start counts as new. Bringing an older
// file to the name does not make it new, nor does any time a program can set.
func TestOnlyAFileFromAfterTheStartIsNew(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the file system's clock to advance")
	}
	folder := t.TempDir()
	write := func(path string) { testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte("x"), 0o600)) }
	file := func(name string) string { return filepath.Join(folder, name) }
	older := []string{"kept", "moved", "linked", "dated"}
	for _, name := range older {
		write(file(name + ".old"))
	}
	time.Sleep(50 * time.Millisecond)
	started := time.Now()
	time.Sleep(50 * time.Millisecond)

	write(file("kept.old"))
	testutil.FailErr(t, "move", os.Rename(file("moved.old"), file("moved")))
	testutil.FailErr(t, "link", os.Link(file("linked.old"), file("linked")))
	future := time.Now().Add(24 * time.Hour)
	testutil.FailErr(t, "set times", os.Chtimes(file("dated.old"), future, future))
	write(file("new"))
	write(file("replaced.tmp"))
	testutil.FailErr(t, "replace", os.Rename(file("replaced.tmp"), file("replaced")))

	for name, want := range map[string]bool{
		"kept.old": false, "moved": false, "linked": false, "dated.old": false, "missing": false,
		"new": true, "replaced": true,
	} {
		if got := createdAfter(file(name), started); got != want {
			t.Errorf("%s: new = %v, want %v", name, got, want)
		}
	}
	// A clock set back during the run dates its files before the start.
	if createdAfter(file("new"), time.Now().Add(time.Hour)) {
		t.Error("a file dated before the start counts as new")
	}
}
