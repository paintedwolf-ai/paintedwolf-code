package viewconfine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/denialprobe"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
)

func reasonOf(t *testing.T, err error) adapter.ReasonCode {
	t.Helper()
	var aErr *adapter.AdapterError
	if !errors.As(err, &aErr) {
		t.Fatalf("not a typed failure: %v", err)
	}
	return aErr.ReasonCode
}

func TestJudgeSeparatesAnUnusableBoundaryFromAnUnenforcedOne(t *testing.T) {
	worked := denialprobe.Result{Step: denialprobe.Step{Kind: denialprobe.Stat, Path: "/a"}}
	refused := denialprobe.Result{Step: denialprobe.Step{Kind: denialprobe.ReadFile, Path: "/b"}, Errno: int(syscall.EPERM)}
	if err := judge([]denialprobe.Result{worked, refused}, 1); err != nil {
		t.Fatalf("worked and refused: %v", err)
	}
	if reason := reasonOf(t, judge([]denialprobe.Result{refused, refused}, 1)); reason != adapter.ReasonConfinementUnavailable {
		t.Fatalf("a refused positive control = %s", reason)
	}
	if reason := reasonOf(t, judge([]denialprobe.Result{worked, worked}, 1)); reason != adapter.ReasonBackingConfinementFailed {
		t.Fatalf("an allowed denial = %s", reason)
	}
	ioFailure := denialprobe.Result{Step: denialprobe.Step{Kind: denialprobe.Connect, Port: 7}, Errno: int(syscall.EIO)}
	if reason := reasonOf(t, judge([]denialprobe.Result{worked, ioFailure}, 1)); reason != adapter.ReasonBackingConfinementFailed {
		t.Fatalf("an unrelated failure proves no denial: %s", reason)
	}

	openFail := denialprobe.Result{
		Step:  denialprobe.Step{Kind: denialprobe.CreateFile, Path: "/a/.pw-confinement-probe"},
		Errno: int(syscall.ENOENT),
		Stage: denialprobe.StageOpen,
	}
	err := judge([]denialprobe.Result{openFail, refused}, 1)
	if reason := reasonOf(t, err); reason != adapter.ReasonConfinementUnavailable {
		t.Fatalf("open failure = %s", reason)
	}
	if !strings.Contains(err.Error(), "create_file (open)") {
		t.Fatalf("open failure diagnostic missing stage: %v", err)
	}

	removeFail := denialprobe.Result{
		Step:  denialprobe.Step{Kind: denialprobe.CreateFile, Path: "/b/.pw-confinement-probe"},
		Errno: int(syscall.ENOENT),
		Stage: denialprobe.StageRemove,
	}
	err = judge([]denialprobe.Result{worked, removeFail}, 1)
	if reason := reasonOf(t, err); reason != adapter.ReasonBackingConfinementFailed {
		t.Fatalf("post-create remove ENOENT must not count as denial: %s", reason)
	}
	if !strings.Contains(err.Error(), "create_file (remove)") {
		t.Fatalf("remove failure diagnostic missing stage: %v", err)
	}
}

func TestRequireNoProbeResidue(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, probeName)
	if err := requireNoProbeResidue(probe); err != nil {
		t.Fatalf("absent probe should pass residue check: %v", err)
	}
	if err := os.WriteFile(probe, []byte{0}, 0o600); err != nil {
		t.Fatalf("seed residue: %v", err)
	}
	err := requireNoProbeResidue(probe)
	if reason := reasonOf(t, err); reason != adapter.ReasonBackingConfinementFailed {
		t.Fatalf("residue check = %s, want %s", reason, adapter.ReasonBackingConfinementFailed)
	}
}
