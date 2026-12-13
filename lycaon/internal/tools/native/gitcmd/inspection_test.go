package gitcmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func (h *harness) gitWithDates(authorDate, committerDate string, args ...string) {
	h.t.Helper()
	cmd := exec.Command(h.bin, args...)
	cmd.Dir = h.root
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + h.root, "GIT_TEMPLATE_DIR=" + h.template}, fixtureEnv...)
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+authorDate, "GIT_COMMITTER_DATE="+committerDate)
	if out, err := cmd.CombinedOutput(); err != nil {
		h.t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func (h *harness) assertMatchesBundledGit(t *testing.T, words ...string) run {
	t.Helper()
	r := h.exec(words...)
	testutil.FailErr(t, strings.Join(words, " "), r.err)
	dir, rest := h.root, words[1:]
	var args []string
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		switch rest[0] {
		case "-C":
			dir, rest = filepath.Join(dir, rest[1]), rest[2:]
		case "-c":
			args, rest = append(args, rest[0], rest[1]), rest[2:]
		default:
			rest = rest[1:]
		}
	}
	args = append(args, rest...)
	stdout, stderr, status := h.direct(dir, args...)
	if r.stdout != stdout || r.stderr != stderr || r.result.Status != status {
		t.Fatalf("%q:\nstdout %q\nwant   %q\nstderr %q\nwant   %q\nstatus %d want %d",
			words, r.stdout, stdout, r.stderr, stderr, r.result.Status, status)
	}
	if r.result.Terminal != toolcontract.ProducerCompleted || !r.result.Complete || r.result.EffectCertainty != toolcontract.NoEffect {
		t.Fatalf("%q: unexpected result %+v", words, r.result)
	}
	return r
}

func newLogInspectionHarness(t *testing.T) *harness {
	t.Helper()
	h := newEmptyHarness(t)
	h.write("MixedCase/File.txt", "base\n")
	h.write("dir with spaces/file name.txt", "space base\n")
	h.write("-leading-dash.txt", "dash base\n")
	h.git("add", "--", "MixedCase/File.txt", "dir with spaces/file name.txt", "-leading-dash.txt")
	h.gitWithDates("2026-01-01T01:02:03Z", "2026-01-02T04:05:06Z", "commit", "-q", "-m", "Init [Core]+ Alpha")
	h.git("tag", "base")

	h.write("MixedCase/File.txt", "base\nupdated\n")
	h.git("add", "--", "MixedCase/File.txt")
	h.gitWithDates("2026-02-03T07:08:09Z", "2026-02-04T10:11:12Z", "commit", "-q", "-m", "Fix ALPHA and Beta")

	h.write("dir with spaces/file name.txt", "space base\nmore\n")
	h.git("add", "--", "dir with spaces/file name.txt")
	h.gitWithDates("2026-03-05T13:14:15Z", "2026-03-06T16:17:18Z", "commit", "-q", "-m", "Refactor Gamma [Core]+")

	h.write("-leading-dash.txt", "dash base\nsecond\n")
	h.git("add", "--", "-leading-dash.txt")
	h.gitWithDates("2026-04-07T19:20:21Z", "2026-04-08T22:23:24Z", "commit", "-q", "-m", "Touch leading dash beta")
	return h
}

func TestLogInspectionMatchesBundledGit(t *testing.T) {
	t.Parallel()
	h := newLogInspectionHarness(t)

	cases := [][]string{
		// Case-insensitive grep spellings.
		{"git", "log", "--grep=alpha", "--oneline"},
		{"git", "log", "-i", "--grep=alpha", "--oneline"},
		{"git", "log", "--regexp-ignore-case", "--grep=alpha", "--oneline"},
		// Multiple patterns and --all-match.
		{"git", "log", "-i", "--grep=alpha", "--grep=gamma", "--oneline"},
		{"git", "log", "-i", "--grep=alpha", "--grep=beta", "--all-match", "--oneline"},
		{"git", "log", "-i", "--grep=alpha", "--grep=gamma", "--all-match", "--oneline"},
		// Fixed-string and extended-regexp matching (long, short, and clustered).
		{"git", "log", "-F", "--grep=[Core]+", "--oneline"},
		{"git", "log", "--fixed-strings", "--grep=[Core]+", "--oneline"},
		{"git", "log", "-iF", "--grep=[core]+", "--oneline"},
		{"git", "log", "-E", "--grep=Alpha|Gamma", "--oneline"},
		{"git", "log", "--extended-regexp", "--grep=Alpha|Gamma", "--oneline"},
		{"git", "log", "-iE", "--grep=alpha|gamma", "--oneline"},
		// Revision ranges and tricky pathspecs (mixed-case, spaces, leading dash).
		{"git", "log", "base..HEAD", "-i", "--grep=beta", "--oneline"},
		{"git", "log", "HEAD..HEAD", "--oneline"},
		{"git", "log", "--oneline", "--", "MixedCase/File.txt"},
		{"git", "log", "--oneline", "--", "dir with spaces/file name.txt"},
		{"git", "log", "--oneline", "--", "-leading-dash.txt"},
		// Author vs committer dates across all common date modes and formats.
		{"git", "log", "--date=short", "--format=%ad|%cd|%aI|%cI|%s"},
		{"git", "log", "--date", "short", "--format=%ad|%cd|%aI|%cI|%s"},
		{"git", "log", "--date=iso", "--format=%ad|%cd|%aI|%cI|%s"},
		{"git", "log", "--date=iso-strict", "--format=%ad|%cd|%aI|%cI|%s"},
		{"git", "log", "--date=relative", "--format=%ad|%cd|%aI|%cI|%s"},
		{"git", "log", "--date=unix", "--format=%ad|%cd|%aI|%cI|%s"},
		{"git", "log", "--date=default", "--format=%ad|%cd|%aI|%cI|%s"},
		{"git", "log", "--date=short", "--pretty=fuller", "-n", "1"},
		{"git", "log", "--date=iso", "-n", "1"},
		{"git", "log", "--date=unix", "--pretty=medium", "-n", "1"},
		// Empty selection and invalid date mode (matches bundled Git error/status).
		{"git", "log", "--grep=no-such-commit-pattern", "--oneline"},
		{"git", "log", "--date=not-a-date-mode", "-n", "1"},
	}

	for _, words := range cases {
		t.Run(strings.Join(words, " "), func(t *testing.T) {
			r := h.assertMatchesBundledGit(t, words...)
			if len(words) >= 3 && words[2] == "--date=short" && strings.HasPrefix(words[3], "--format=") {
				// Verify %ad and %cd differ and %aI stays strict ISO-8601 under --date=short.
				if !strings.Contains(r.stdout, "2026-04-07|2026-04-08|2026-04-07T19:20:21Z|2026-04-08T22:23:24Z|") {
					t.Fatalf("unexpected date semantics: %q", r.stdout)
				}
			}
		})
	}

	// Unsupported neighboring options are refused before Git runs.
	for _, argv := range [][]string{
		{"git", "log", "-P", "--grep=alpha"},
		{"git", "log", "--perl-regexp", "--grep=alpha"},
		{"git", "log", "--invert-grep", "--grep=alpha"},
	} {
		h.exec(argv...).refused(t, strings.Join(argv, " "), "COMMAND_OPTION_UNSUPPORTED")
	}
}

func newDiffInspectionHarness(t *testing.T) *harness {
	t.Helper()
	h := newEmptyHarness(t)
	h.write("MixedCase/Keep.txt", "line 1\nline 2\nline 3\nline 4\nline 5\n")
	h.write("dir with spaces/to rename.txt", "alpha 1\nalpha 2\nalpha 3\nalpha 4\nalpha 5\n")
	h.write("-dash-mod.txt", "orig 1\norig 2\n")
	h.write("delete-me.txt", "bye\n")
	h.git("add", "--", "MixedCase/Keep.txt", "dir with spaces/to rename.txt", "-dash-mod.txt", "delete-me.txt")
	h.git("commit", "-q", "-m", "base")

	// Staged changes: added, modified, deleted, renamed, copied from unmodified file.
	h.write("added.txt", "brand new\n")
	h.write("-dash-mod.txt", "orig 1\norig 2\nchanged\n")
	h.git("rm", "-q", "--", "delete-me.txt")
	h.git("mv", "--", "dir with spaces/to rename.txt", "dir with spaces/renamed file.txt")
	h.write("MixedCase/Copied.txt", "line 1\nline 2\nline 3\nline 4\nline 5\n")
	h.git("add", "--", "added.txt", "-dash-mod.txt", "MixedCase/Copied.txt")

	// Unstaged worktree change on leading-dash path and mixed-case path.
	h.write("-dash-mod.txt", "orig 1\norig 2\nchanged\nworktree\n")
	h.write("MixedCase/Keep.txt", "line 1\nline 2\nline 3\nline 4\nline 5\nworktree\n")
	return h
}

func TestDiffFilterAndRenameCopyMatchBundledGit(t *testing.T) {
	t.Parallel()
	h := newDiffInspectionHarness(t)

	cases := [][]string{
		// Common added/modified/deleted combinations.
		{"git", "diff", "--cached", "--diff-filter=A", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter=M", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter=D", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter=AM", "--name-only"},
		{"git", "diff", "--cached", "--diff-filter=MD", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter", "AM", "--name-status"},
		// Exclusions (lowercase).
		{"git", "diff", "--cached", "--diff-filter=a", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter=d", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter=am", "--name-status"},
		// All-or-none modifier (*).
		{"git", "diff", "--cached", "--diff-filter=*M", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter=*T", "--name-status"},
		{"git", "diff", "--cached", "--diff-filter=*R", "--name-status"},
		// Real rename detection.
		{"git", "diff", "--cached", "--diff-filter=R", "--name-status"},
		{"git", "diff", "--cached", "-M", "--diff-filter=R", "--name-status"},
		{"git", "diff", "--cached", "-M50%", "--diff-filter=R", "--name-status"},
		{"git", "diff", "--cached", "--find-renames=50%", "--diff-filter=R", "--name-status"},
		// Real copy detection: empty without -C/--find-copies-harder, populated with --find-copies-harder.
		{"git", "diff", "--cached", "--diff-filter=C", "--name-status"},
		{"git", "diff", "--cached", "-C", "--diff-filter=C", "--name-status"},
		{"git", "diff", "--cached", "--find-copies", "--find-copies-harder", "--diff-filter=C", "--name-status"},
		{"git", "diff", "--cached", "-C50%", "--find-copies-harder", "--diff-filter=C", "--name-status"},
		{"git", "diff", "--cached", "--find-copies=50%", "--find-copies-harder", "--diff-filter=C", "--name-status"},
		// Global -C combined with subcommand -C.
		{"git", "-C", "MixedCase", "diff", "--cached", "-C", "--find-copies-harder", "--diff-filter=C", "--name-status"},
		// NUL output and tricky pathspecs (spaces, mixed-case, leading dash).
		{"git", "diff", "--cached", "--diff-filter=AMR", "--name-status", "-z"},
		{"git", "diff", "--diff-filter=M", "--name-only", "-z", "--", "-dash-mod.txt"},
		{"git", "diff", "--cached", "--diff-filter=R", "--name-only", "--", "dir with spaces/renamed file.txt"},
		{"git", "diff", "--diff-filter=M", "--name-status", "--", "MixedCase/Keep.txt"},
		// Empty selection.
		{"git", "diff", "--diff-filter=U", "--name-only"},
	}

	for _, words := range cases {
		t.Run(strings.Join(words, " "), func(t *testing.T) {
			r := h.assertMatchesBundledGit(t, words...)
			if strings.Join(words, " ") == "git diff --cached --find-copies --find-copies-harder --diff-filter=C --name-status" {
				if !strings.Contains(r.stdout, "C100\tMixedCase/Keep.txt\tMixedCase/Copied.txt") {
					t.Fatalf("expected copy detection output, got %q", r.stdout)
				}
			}
		})
	}

	// Unsupported neighboring options.
	for _, argv := range [][]string{
		{"git", "diff", "--no-index", "added.txt", "-dash-mod.txt"},
		{"git", "diff", "--ext-diff"},
	} {
		h.exec(argv...).refused(t, strings.Join(argv, " "), "COMMAND_OPTION_UNSUPPORTED")
	}
}

func newConflictInspectionHarness(t *testing.T) *harness {
	t.Helper()
	h := newEmptyHarness(t)
	h.write("MixedCase/Conflict File.txt", "base line\n")
	h.write("-dash-conflict.txt", "dash base\n")
	h.write("clean.txt", "unchanged\n")
	h.git("add", "--", "MixedCase/Conflict File.txt", "-dash-conflict.txt", "clean.txt")
	h.git("commit", "-q", "-m", "base")

	h.git("checkout", "-q", "-b", "side")
	h.write("MixedCase/Conflict File.txt", "side line\n")
	h.write("-dash-conflict.txt", "dash side\n")
	h.git("add", "--", "MixedCase/Conflict File.txt", "-dash-conflict.txt")
	h.git("commit", "-q", "-m", "side changes")

	h.git("checkout", "-q", "main")
	h.write("MixedCase/Conflict File.txt", "main line\n")
	h.write("-dash-conflict.txt", "dash main\n")
	h.git("add", "--", "MixedCase/Conflict File.txt", "-dash-conflict.txt")
	h.git("commit", "-q", "-m", "main changes")

	// Trigger a real merge conflict (exit 1 expected).
	_, _, status := h.direct(h.root, "merge", "side")
	if status == 0 {
		t.Fatal("expected merge conflict")
	}
	return h
}

func TestConflictInspectionLsFilesStatusShowMatchBundledGit(t *testing.T) {
	t.Parallel()
	h := newConflictInspectionHarness(t)

	cases := [][]string{
		// git diff --diff-filter=U and exclusions/all-or-none on conflicts.
		{"git", "diff", "--diff-filter=U", "--name-only"},
		{"git", "diff", "--diff-filter=U", "--name-status"},
		{"git", "diff", "--diff-filter=U", "--name-only", "-z"},
		{"git", "diff", "--diff-filter=U", "--name-only", "--", "-dash-conflict.txt"},
		{"git", "diff", "--diff-filter=U", "--name-only", "--", "MixedCase/Conflict File.txt"},
		{"git", "diff", "--diff-filter=*U", "--name-only"},
		{"git", "diff", "--diff-filter=u", "--name-only"},
		// git ls-files -u / --unmerged with stage and NUL output.
		{"git", "ls-files", "-u"},
		{"git", "ls-files", "--unmerged"},
		{"git", "ls-files", "-u", "-z"},
		{"git", "ls-files", "-uz"},
		{"git", "ls-files", "--unmerged", "-s"},
		{"git", "ls-files", "-u", "--", "-dash-conflict.txt"},
		{"git", "ls-files", "-u", "-z", "--", "MixedCase/Conflict File.txt"},
		// git status --porcelain versions (bare, v1, v2, 1, 2, invalid v3).
		{"git", "status", "--porcelain"},
		{"git", "status", "--porcelain=v1"},
		{"git", "status", "--porcelain=v2"},
		{"git", "status", "--porcelain=1"},
		{"git", "status", "--porcelain=2"},
		{"git", "status", "--porcelain=v2", "-z"},
		{"git", "status", "--porcelain=v1", "--", "-dash-conflict.txt"},
		{"git", "status", "--porcelain=v3"},
		// git show :1:path, :2:path, :3:path for mixed-case/space and leading-dash paths.
		{"git", "show", ":1:MixedCase/Conflict File.txt"},
		{"git", "show", ":2:MixedCase/Conflict File.txt"},
		{"git", "show", ":3:MixedCase/Conflict File.txt"},
		{"git", "show", ":1:-dash-conflict.txt"},
		{"git", "show", ":2:-dash-conflict.txt"},
		{"git", "show", ":3:-dash-conflict.txt"},
	}

	for _, words := range cases {
		t.Run(strings.Join(words, " "), func(t *testing.T) {
			h.assertMatchesBundledGit(t, words...)
		})
	}

	// Verify stage blobs return exact stage contents.
	if got := h.exec("git", "show", ":1:-dash-conflict.txt").stdout; got != "dash base\n" {
		t.Fatalf(":1:-dash-conflict.txt = %q", got)
	}
	if got := h.exec("git", "show", ":2:-dash-conflict.txt").stdout; got != "dash main\n" {
		t.Fatalf(":2:-dash-conflict.txt = %q", got)
	}
	if got := h.exec("git", "show", ":3:-dash-conflict.txt").stdout; got != "dash side\n" {
		t.Fatalf(":3:-dash-conflict.txt = %q", got)
	}
}

func TestInspectionCatalogDeclaresNewFormsAndPorcelainVersions(t *testing.T) {
	t.Parallel()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)

	byName := map[string]toolcontract.CommandSpecification{}
	for _, spec := range catalog.Commands {
		byName[spec.Name] = spec
	}

	hasForm := func(name, scope, spelling string) (toolcontract.OptionForm, bool) {
		spec, ok := byName[name]
		if !ok {
			return toolcontract.OptionForm{}, false
		}
		for _, f := range spec.Forms {
			if f.Scope != scope {
				continue
			}
			for _, s := range f.Spellings {
				if s == spelling {
					return f, true
				}
			}
		}
		return toolcontract.OptionForm{}, false
	}

	for _, want := range []struct {
		cmd, scope, spelling, consumption string
		arity                             int
	}{
		{"git log", "subcommand", "-i", "fixed", 0},
		{"git log", "subcommand", "--regexp-ignore-case", "fixed", 0},
		{"git log", "subcommand", "--all-match", "fixed", 0},
		{"git log", "subcommand", "-F", "fixed", 0},
		{"git log", "subcommand", "--fixed-strings", "fixed", 0},
		{"git log", "subcommand", "-E", "fixed", 0},
		{"git log", "subcommand", "--extended-regexp", "fixed", 0},
		{"git log", "subcommand", "--date", "fixed", 1},
		{"git diff", "subcommand", "--diff-filter", "fixed", 1},
		{"git diff", "subcommand", "-M", "optional-attached-value", -1},
		{"git diff", "subcommand", "--find-renames", "optional-attached-value", -1},
		{"git diff", "subcommand", "-C", "optional-attached-value", -1},
		{"git diff", "subcommand", "--find-copies", "optional-attached-value", -1},
		{"git diff", "subcommand", "--find-copies-harder", "fixed", 0},
		{"git ls-files", "subcommand", "-u", "fixed", 0},
		{"git ls-files", "subcommand", "--unmerged", "fixed", 0},
		{"git status", "subcommand", "--porcelain", "optional-attached-value", -1},
	} {
		form, ok := hasForm(want.cmd, want.scope, want.spelling)
		if !ok {
			t.Fatalf("%s missing declared %s option %s", want.cmd, want.scope, want.spelling)
		}
		if form.Arity != want.arity || form.Consumption != want.consumption {
			t.Fatalf("%s %s (%s) = arity:%d consumption:%q, want arity:%d consumption:%q",
				want.cmd, want.spelling, want.scope, form.Arity, form.Consumption, want.arity, want.consumption)
		}
	}

	porcelain, ok := hasForm("git status", "subcommand", "--porcelain")
	if !ok || porcelain.ValueRole != "v1|v2" {
		t.Fatalf("git status --porcelain value_role = %q, want v1|v2", porcelain.ValueRole)
	}
}
