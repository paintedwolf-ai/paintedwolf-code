package gitcmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRestoreFolderFromSourceTakesEveryNamedFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	names := []string{"forms/plain.txt", "forms/trailing ", "forms/\u00e9.txt"}
	for _, name := range names {
		h.write(name, "old\n")
	}
	h.git("add", "--", "forms")
	h.git("commit", "-q", "-m", "old")
	for _, name := range names {
		h.write(name, "new\n")
	}
	h.git("add", "--", "forms")
	h.git("commit", "-q", "-m", "new")

	missing := h.exec("git", "restore", "--source", "no-such-ref", "--", "forms")
	if missing.err == nil && missing.result.Status == 0 {
		t.Fatalf("restoring from a ref that does not exist succeeded: %+v", missing.result)
	}

	h.git("mv", "forms/plain.txt", "forms/moved.txt")

	restored := h.exec("git", "restore", "--source", "HEAD~1", "--", "forms")
	if restored.err != nil || restored.result.Status != 0 {
		t.Fatalf("restore: %+v err=%v stderr=%q", restored.result, restored.err, restored.stderr)
	}
	for _, name := range names {
		got, err := os.ReadFile(filepath.Join(h.root, filepath.FromSlash(name)))
		testutil.FailErr(t, "read "+name, err)
		if string(got) != "old\n" {
			t.Errorf("%q holds %q, want the version of the source", name, got)
		}
	}
}
