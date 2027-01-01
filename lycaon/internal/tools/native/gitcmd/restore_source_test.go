package gitcmd

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestRestoreFolderFromSourceKeepsExactNames(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	names := []string{" sub first.txt", "sub/line\nbreak.txt ", "sub/\"ü\".txt", "sub/plain.txt", "sub/[a].txt"}
	for _, name := range names {
		h.write(name, "old\n")
	}
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "old")
	h.git("tag", "old")
	h.git("mv", "sub/plain.txt", "sub/renamed.txt")
	for _, name := range names {
		if name != "sub/plain.txt" {
			h.write(name, "new\n")
		}
	}
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "new")

	if r := h.exec("git", "restore", "-s", "old", "sub"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	for _, name := range names[1:] {
		if got := h.read(name); got != "old\n" {
			t.Errorf("%q = %q after the restore", name, got)
		}
	}
	if got := h.read(names[0]); got != "new\n" {
		t.Errorf("the restore reached %q outside its folder: %q", names[0], got)
	}
	if !h.absent("sub/renamed.txt") {
		t.Error("a file absent from the source stayed")
	}
	if r := h.exec("git", "restore", "-s", "old", "."); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore everything: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
	if got := h.read(names[0]); got != "old\n" {
		t.Errorf("%q = %q after the restore", names[0], got)
	}
}

func TestRestoreFolderReportsAnUnknownSource(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("reset", "-q", "--hard")
	r := h.exec("git", "restore", "-s", "no-such-commit", "sub")
	if r.err != nil || r.result.Status != 128 || r.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("restore: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
	}
}
