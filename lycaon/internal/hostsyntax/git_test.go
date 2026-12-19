package hostsyntax_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

type gitRepo struct {
	t   *testing.T
	git string
	dir string
}

func (r gitRepo) run(args ...string) string {
	r.t.Helper()
	cmd := exec.Command(r.git, args...)
	cmd.Dir = r.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + r.dir, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %q: %v\n%s", args[0], err, out)
	}
	return string(out)
}

func (r gitRepo) fails(args ...string) bool {
	r.t.Helper()
	cmd := exec.Command(r.git, args...)
	cmd.Dir = r.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + r.dir, "GIT_CONFIG_NOSYSTEM=1"}
	return cmd.Run() != nil
}

func (r gitRepo) read(name string) string {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.dir, ".git", name))
	if err != nil {
		r.t.Fatalf("read %s: %v", name, err)
	}
	return string(raw)
}

// Git writes bisect's pathspec and log in sq_quote form and replays the log
// by dequoting it; the encoder must produce git's bytes, and git must replay
// a log the encoder wrote to the same pathspec.
func TestGitQuotedWordsMatchGitBisectFiles(t *testing.T) {
	repo := gitRepo{t: t, git: bundledGit(t), dir: t.TempDir()}
	repo.run("init", "-q")
	// Git on macOS rewrites decomposed arguments to precomposed form; the
	// record must hold the words exactly as given.
	repo.run("config", "core.precomposeUnicode", "false")
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(repo.dir, "f"), []byte{byte('0' + i)}, 0o600); err != nil {
			t.Fatalf("write f: %v", err)
		}
		repo.run("add", "f")
		repo.run("commit", "-q", "-m", "c")
	}
	bad := strings.TrimSpace(repo.run("rev-parse", "HEAD"))
	good := strings.TrimSpace(repo.run("rev-parse", "HEAD~2"))
	// Git reads BISECT_NAMES and BISECT_LOG a line at a time and cannot read
	// back its own record of a word holding a newline; the record encoder
	// refuses exactly those words.
	var names []string
	for _, name := range hostileNames() {
		if _, err := hostsyntax.GitRecordWords("--", "f", name); err == nil {
			names = append(names, name)
			continue
		}
		if repo.fails("bisect", "start", bad, good, "--", "f", name) {
			repo.fails("bisect", "reset") // clears whatever the failed start left
			continue
		}
		t.Errorf("the record encoder refused %q, which git reads back", name)
	}
	pathspec := append([]string{"--", "f"}, names...)
	repo.run(append([]string{"bisect", "start", bad, good}, pathspec...)...)
	record, err := hostsyntax.GitRecordWords(pathspec...)
	if err != nil {
		t.Fatalf("the record encoder refused words git reads back: %v", err)
	}
	if got, want := repo.read("BISECT_NAMES"), " "+record+"\n"; got != want {
		t.Fatalf("BISECT_NAMES differs from the encoder:\n git %q\n enc %q", got, want)
	}
	if want := "git bisect start " + hostsyntax.GitQuotedWords(append([]string{bad, good}, pathspec...)...) + "\n"; !strings.Contains(repo.read("BISECT_LOG"), want) {
		t.Fatalf("BISECT_LOG does not record the encoded start line")
	}
	repo.run("bisect", "reset")

	log := filepath.Join(t.TempDir(), "log")
	line := "git bisect start " + hostsyntax.GitQuotedWords(append([]string{bad, good}, pathspec...)...) + "\n"
	if err := os.WriteFile(log, []byte(line), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	repo.run("bisect", "replay", log)
	if got, want := repo.read("BISECT_NAMES"), " "+hostsyntax.GitQuotedWords(pathspec...)+"\n"; got != want {
		t.Fatalf("replayed pathspec differs:\n git %q\n enc %q", got, want)
	}
}
