package command_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitengine"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAskNativeGitInspectionZeroFallbackAndUnchangedRepo(t *testing.T) {
	gittestsetup.Enable()
	bin, err := gitengine.BinaryPath()
	testutil.FailErr(t, "bundled git", err)

	f := newAskComposedFixture(t)
	runGitCLI(t, bin, f.Dir, "init", "-q", "-b", "main")
	testutil.FailErr(t, "seed mixed case", os.MkdirAll(filepath.Join(f.Dir, "MixedCase"), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(f.Dir, "MixedCase", "Conflict File.txt"), []byte("base\n"), 0o644))
	testutil.FailErr(t, "write dash", os.WriteFile(filepath.Join(f.Dir, "-dash.txt"), []byte("dash base\n"), 0o644))
	runGitCLI(t, bin, f.Dir, "add", "--", "MixedCase/Conflict File.txt", "-dash.txt")
	runGitCLI(t, bin, f.Dir, "commit", "-q", "-m", "Init [Core]+ Alpha")

	runGitCLI(t, bin, f.Dir, "checkout", "-q", "-b", "side")
	testutil.FailErr(t, "side file", os.WriteFile(filepath.Join(f.Dir, "MixedCase", "Conflict File.txt"), []byte("side\n"), 0o644))
	testutil.FailErr(t, "side dash", os.WriteFile(filepath.Join(f.Dir, "-dash.txt"), []byte("dash side\n"), 0o644))
	runGitCLI(t, bin, f.Dir, "add", "--", "MixedCase/Conflict File.txt", "-dash.txt")
	runGitCLI(t, bin, f.Dir, "commit", "-q", "-m", "Side ALPHA Beta")

	runGitCLI(t, bin, f.Dir, "checkout", "-q", "main")
	testutil.FailErr(t, "main file", os.WriteFile(filepath.Join(f.Dir, "MixedCase", "Conflict File.txt"), []byte("main\n"), 0o644))
	testutil.FailErr(t, "main dash", os.WriteFile(filepath.Join(f.Dir, "-dash.txt"), []byte("dash main\n"), 0o644))
	runGitCLI(t, bin, f.Dir, "add", "--", "MixedCase/Conflict File.txt", "-dash.txt")
	runGitCLI(t, bin, f.Dir, "commit", "-q", "-m", "Main ALPHA Beta")

	// Create a real conflict without failing the test (merge returns 1).
	if err := runGitAllowConflict(bin, f.Dir, "merge", "side"); err != nil {
		testutil.FailErr(t, "merge conflict setup", err)
	}

	gitDirBefore := snapshotTreeBytes(t, filepath.Join(f.Dir, ".git"))
	f.resetLaunches()

	program := strings.Join([]string{
		`git log -i --grep=alpha --grep=beta --all-match --date=short --format=%ad:%s -n 1`,
		`git log -F --grep='[Core]+' --oneline`,
		`git log -E --grep='Main|Init' --oneline -- -dash.txt`,
		`git diff --diff-filter=U --name-only`,
		`git ls-files -u -- -dash.txt`,
		`git status --porcelain=v2 -- -dash.txt`,
		`git show :1:-dash.txt`,
		`git show :2:-dash.txt`,
		`git show :3:-dash.txt`,
	}, "; ")

	raw, err := f.Call(t, t.Context(), program)
	testutil.FailErr(t, "ask native git inspection", err)
	out := decodeOutcome(t, raw)
	if out.Status != 0 || out.Refusal != nil {
		t.Fatalf("ask inspection outcome = %+v", out)
	}
	for _, want := range []string{"Main ALPHA Beta", "Init [Core]+ Alpha", "-dash.txt", "dash base", "dash main", "dash side"} {
		if !strings.Contains(out.Stdout, want) {
			t.Fatalf("stdout missing %q:\n%s", want, out.Stdout)
		}
	}

	gitDirAfter := snapshotTreeBytes(t, filepath.Join(f.Dir, ".git"))
	assertTreeSnapshotEqual(t, ".git directory and index", gitDirBefore, gitDirAfter)

	if len(f.recordedLaunches()) == 0 {
		t.Fatal("expected native confined Git launches, got none")
	}
}

func runGitAllowConflict(bin, dir string, args ...string) error {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.test",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.test",
	)
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 {
			return nil
		}
		return err
	}
	return nil
}
