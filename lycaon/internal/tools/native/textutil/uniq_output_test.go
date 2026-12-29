//go:build darwin || linux

package textutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUniqOutputPreservesDestinationOnMissingAndUnreadableInput(t *testing.T) {
	h := newHarness(t)
	h.seed("out.txt", "keep\n")

	missing := h.run("uniq missing.txt out.txt", "")
	missing.expectOutput(t, "uniq missing input", "", 1)
	if missing.stderr == "" {
		t.Fatal("uniq missing input produced empty stderr")
	}
	if got := h.read("out.txt"); got != "keep\n" {
		t.Fatalf("out.txt after missing input = %q, want %q", got, "keep\n")
	}

	testutil.FailErr(t, "mkdir dir", os.Mkdir(filepath.Join(h.root, "dir"), 0o755))
	dirRun := h.run("uniq dir out.txt", "")
	dirRun.expectOutput(t, "uniq directory input", "", 1)
	if dirRun.stderr == "" {
		t.Fatal("uniq directory input produced empty stderr")
	}
	if got := h.read("out.txt"); got != "keep\n" {
		t.Fatalf("out.txt after directory input = %q, want %q", got, "keep\n")
	}

	if os.Geteuid() != 0 {
		unreadable := filepath.Join(h.root, "unreadable.txt")
		testutil.FailErr(t, "seed unreadable", os.WriteFile(unreadable, []byte("secret\n"), 0o600))
		testutil.FailErr(t, "chmod unreadable", os.Chmod(unreadable, 0o000))
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

		denied := h.run("uniq unreadable.txt out.txt", "")
		denied.expectOutput(t, "uniq unreadable input", "", 1)
		if denied.stderr == "" {
			t.Fatal("uniq unreadable input produced empty stderr")
		}
		if got := h.read("out.txt"); got != "keep\n" {
			t.Fatalf("out.txt after unreadable input = %q, want %q", got, "keep\n")
		}
	}

	h.seed("in.txt", "a\na\nb\n")
	ok := h.run("uniq in.txt out.txt", "")
	ok.expectOutput(t, "uniq valid input", "", 0)
	if got := h.read("out.txt"); got != "a\nb\n" {
		t.Fatalf("out.txt after valid input = %q, want %q", got, "a\nb\n")
	}
}

func TestSedWriteFilePreservesDestinationOnMissingInput(t *testing.T) {
	h := newHarness(t)
	h.seed("out.txt", "keep\n")

	missing := h.run("sed -n 'w out.txt' missing.txt", "")
	missing.expectOutput(t, "sed w missing input", "", 2)
	if got := h.read("out.txt"); got != "keep\n" {
		t.Fatalf("out.txt after sed missing input = %q, want %q", got, "keep\n")
	}

	h.seed("in.txt", "hello\n")
	ok := h.run("sed -n 'w out.txt' in.txt", "")
	ok.expectOutput(t, "sed w valid input", "", 0)
	if got := h.read("out.txt"); got != "hello\n" {
		t.Fatalf("out.txt after sed valid input = %q, want %q", got, "hello\n")
	}
}
