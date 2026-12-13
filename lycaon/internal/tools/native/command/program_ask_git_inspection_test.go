package command_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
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

	// Trigger a real merge conflict and assert the conflict exit status (1).
	runGitExpectConflict(t, bin, f.Dir, "merge", "side")

	// Snapshot both worktree files and .git (including index) before running Ask inspection.
	repoBefore := snapshotTreeBytes(t, f.Dir)
	wantScratch := fspath.CanonicalPath(f.ScratchDir)

	stages := []struct {
		name    string
		program string
		oracle  []string
	}{
		{
			name:    "log-ignore-case-all-match-date-short",
			program: `git log -i --grep=alpha --grep=beta --all-match --date=short --format=%ad:%s -n 1`,
			oracle:  []string{"log", "-i", "--grep=alpha", "--grep=beta", "--all-match", "--date=short", "--format=%ad:%s", "-n", "1"},
		},
		{
			name:    "log-fixed-strings",
			program: `git log -F --grep='[Core]+' --oneline`,
			oracle:  []string{"log", "-F", "--grep=[Core]+", "--oneline"},
		},
		{
			name:    "log-extended-regexp-leading-dash-pathspec",
			program: `git log -E --grep='Main|Init' --oneline -- -dash.txt`,
			oracle:  []string{"log", "-E", "--grep=Main|Init", "--oneline", "--", "-dash.txt"},
		},
		{
			name:    "diff-filter-unmerged",
			program: `git diff --diff-filter=U --name-only`,
			oracle:  []string{"diff", "--diff-filter=U", "--name-only"},
		},
		{
			name:    "diff-filter-exclude-unmerged-empty",
			program: `git diff --diff-filter=u --name-only`,
			oracle:  []string{"diff", "--diff-filter=u", "--name-only"},
		},
		{
			name:    "ls-files-unmerged-leading-dash",
			program: `git ls-files -u -- -dash.txt`,
			oracle:  []string{"ls-files", "-u", "--", "-dash.txt"},
		},
		{
			name:    "ls-files-unmerged-nul-mixed-case",
			program: `git ls-files -u -z -- "MixedCase/Conflict File.txt"`,
			oracle:  []string{"ls-files", "-u", "-z", "--", "MixedCase/Conflict File.txt"},
		},
		{
			name:    "status-porcelain-v2-leading-dash",
			program: `git status --porcelain=v2 -- -dash.txt`,
			oracle:  []string{"status", "--porcelain=v2", "--", "-dash.txt"},
		},
		{
			name:    "show-stage-1-leading-dash",
			program: `git show :1:-dash.txt`,
			oracle:  []string{"show", ":1:-dash.txt"},
		},
		{
			name:    "show-stage-2-leading-dash",
			program: `git show :2:-dash.txt`,
			oracle:  []string{"show", ":2:-dash.txt"},
		},
		{
			name:    "show-stage-3-leading-dash",
			program: `git show :3:-dash.txt`,
			oracle:  []string{"show", ":3:-dash.txt"},
		},
	}

	for _, stage := range stages {
		t.Run(stage.name, func(t *testing.T) {
			f.resetLaunches()
			raw, err := f.Call(t, t.Context(), stage.program)
			testutil.FailErr(t, "ask "+stage.name, err)
			out := decodeOutcome(t, raw)

			wantStdout, wantStderr, wantStatus := runGitOracle(t, bin, f.Dir, stage.oracle...)
			if out.Refusal != nil || out.Status != wantStatus {
				t.Fatalf("%s: outcome status=%d state=%q stop_code=%q refusal=%+v stderr=%q nonzero=%+v, want status=%d",
					stage.name, out.Status, out.State, out.StopCode, out.Refusal, out.Stderr, out.NonzeroExecutions, wantStatus)
			}
			if out.Stdout != wantStdout || out.Stderr != wantStderr {
				t.Fatalf("%s:\nstdout=%q\nwant  =%q\nstderr=%q\nwant  =%q", stage.name, out.Stdout, wantStdout, out.Stderr, wantStderr)
			}
			if out.ExecutedChildren != 1 || out.NativeGaps != 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 || len(out.NonzeroExecutions) != 0 {
				t.Fatalf("%s: unexpected execution summary children=%d native_gaps=%d completed_effects=%d uncertain_effects=%d nonzero=%+v",
					stage.name, out.ExecutedChildren, out.NativeGaps, out.CompletedEffects, out.UncertainEffects, out.NonzeroExecutions)
			}

			launches := f.recordedLaunches()
			if len(launches) != 1 {
				t.Fatalf("%s: expected exactly 1 native confined Git launch, got %d", stage.name, len(launches))
			}
			conf := launches[0].Confinement
			if conf == nil {
				t.Fatalf("%s: launch missing confinement", stage.name)
			}
			if conf.Network != confine.NetworkProxyOnly || len(conf.DirectIPPermits) != 0 || conf.SocksProxyEnv {
				t.Fatalf("%s: unexpected network confinement: network=%v directIP=%v socks=%t", stage.name, conf.Network, conf.DirectIPPermits, conf.SocksProxyEnv)
			}
			if len(conf.GrantedWriteRoots) != 0 || len(conf.Roots) != 0 || fspath.CanonicalPath(conf.Workspaces.SessionScratch) != wantScratch {
				t.Fatalf("%s: write roots = %v (granted=%v) scratch=%q, want only scratch %q", stage.name, conf.Roots, conf.GrantedWriteRoots, conf.Workspaces.SessionScratch, wantScratch)
			}
		})
	}

	// Verify both the worktree files and .git/index are byte-for-byte unchanged.
	repoAfter := snapshotTreeBytes(t, f.Dir)
	assertTreeSnapshotEqual(t, "worktree and .git repository", repoBefore, repoAfter)
}

func runGitExpectConflict(t *testing.T, bin, dir string, args ...string) {
	t.Helper()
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
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("git %v: expected merge conflict exit 1, got err=%v output=%s", args, err, out)
	}
}

func runGitOracle(t *testing.T, bin, dir string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bin, append([]string{"-c", "color.ui=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_PAGER=cat",
		"GIT_OPTIONAL_LOCKS=0",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	status := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		status = exit.ExitCode()
	} else if err != nil {
		testutil.FailErr(t, "run bundled git oracle", err)
	}
	return stdout.String(), stderr.String(), status
}
