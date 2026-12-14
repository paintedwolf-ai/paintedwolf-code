package mutation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestMutationUtilitiesAndInvocationBoundary(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]string{
		"existing.txt": "hello\n",
		"empty/.keep":  "",
	})
	testutil.FailErr(t, "remove keep", os.Remove(filepath.Join(h.root, "empty", ".keep")))

	outside := t.TempDir()
	outsideDir := filepath.Join(outside, "extdir")
	testutil.FailErr(t, "mkdir outside dir", os.MkdirAll(outsideDir, 0o755))
	outsideFile := filepath.Join(outside, "ext.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideFile, []byte("keep"), 0o600))
	testutil.FailErr(t, "symlink outside dir", os.Symlink(outsideDir, filepath.Join(h.root, "linkdir")))
	testutil.FailErr(t, "symlink outside file", os.Symlink(outsideFile, filepath.Join(h.root, "linkfile")))

	traversalDir := "../" + filepath.Base(outside) + "/extdir"
	traversalNewDir := "../" + filepath.Base(outside) + "/newdir"
	traversalFile := "../" + filepath.Base(outside) + "/ext.txt"

	// 1. rmdir (#766): positive removes empty in-root dir; negative refuses traversal and symlink escape.
	res := h.run("", "rmdir", "empty")
	if res.err != nil || res.result.Status != 0 {
		t.Fatalf("rmdir empty failed: status=%d err=%v stderr=%q", res.result.Status, res.err, res.stderr)
	}
	for _, bad := range []string{traversalDir, "linkdir/sub"} {
		r := h.run("", "rmdir", bad)
		if r.err == nil && r.result.Status == 0 {
			t.Fatalf("rmdir %q succeeded, want refusal", bad)
		}
		if r.result.Terminal == toolcontract.ProducerRefused && r.result.Status != 2 {
			t.Fatalf("rmdir %q refused status = %d, want 2", bad, r.result.Status)
		}
	}
	if _, err := os.Stat(outsideDir); err != nil {
		t.Fatalf("outside dir affected by rmdir: %v", err)
	}

	// 2. mkdir (#768, #769, #627): positive creates in-root dir; negative refuses traversal and symlink escape.
	res = h.run("", "mkdir", "created")
	if res.err != nil || res.result.Status != 0 {
		t.Fatalf("mkdir created failed: status=%d err=%v stderr=%q", res.result.Status, res.err, res.stderr)
	}
	for _, bad := range []string{traversalNewDir, "linkdir/escape-child"} {
		r := h.run("", "mkdir", bad)
		if r.err == nil && r.result.Status == 0 {
			t.Fatalf("mkdir %q succeeded, want refusal", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "newdir")); !os.IsNotExist(err) {
		t.Fatalf("outside newdir was created: stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "escape-child")); !os.IsNotExist(err) {
		t.Fatalf("outside escape-child was created: stat err = %v", err)
	}

	// 3. touch (#770) and invocation.settle (#763): positive touches in-root file;
	// negative refuses traversal/escape with ProducerRefused (status 2).
	res = h.run("", "touch", "touched.txt")
	if res.err != nil || res.result.Status != 0 {
		t.Fatalf("touch touched.txt failed: status=%d err=%v stderr=%q", res.result.Status, res.err, res.stderr)
	}
	r := h.run("", "touch", traversalFile)
	if r.err == nil || r.result.Terminal != toolcontract.ProducerRefused || r.result.Status != 2 {
		t.Fatalf("touch traversal = status=%d terminal=%v err=%v stderr=%q, want ProducerRefused status 2", r.result.Status, r.result.Terminal, r.err, r.stderr)
	}
	if r := h.run("", "touch", "linkfile"); r.err == nil && r.result.Status == 0 {
		t.Fatal("touch linkfile succeeded on symlink escaping root")
	}
	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "keep" {
		t.Fatalf("outside file altered by touch: data=%q err=%v", data, err)
	}
}
