package sensitivepath_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A write asks where Git would run what is written, and nowhere else.
func TestHooksAreWhatGitRuns(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	repository := func(dir, config string) {
		for _, sub := range []string{"objects", "refs", "hooks"} {
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, sub), 0o755))
		}
		testutil.FailErr(t, "HEAD", os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
		testutil.FailErr(t, "config", os.WriteFile(filepath.Join(dir, "config"), []byte(config), 0o644))
	}
	repository(filepath.Join(root, "clone", ".git"), "")
	repository(filepath.Join(root, "clone", ".git", "modules", "vendor"), "")
	repository(filepath.Join(root, "bare.git"), "")
	repository(filepath.Join(root, "named", ".git"), "[core]\n\thooksPath = tools/git\n")

	cat := bundled(t)
	for path, want := range map[string]bool{
		"clone/.git/hooks":                           true,
		"clone/.git/hooks/pre-commit":                true,
		"clone/.git/modules/vendor/hooks/pre-commit": true,
		"bare.git/hooks/update":                      true,
		"named/tools/git/pre-commit":                 true,
		"named/tools/build.sh":                       false,
		"clone/src/hooks":                            false,
		"clone/src/hooks/use-theme.ts":               false,
		"plain/hooks":                                false,
	} {
		match, ok := cat.Match(filepath.Join(root, path), sensitivepath.ModeWrite)
		if ok != want || ok && match.ID != "git-hooks" {
			t.Errorf("writing %s = %+v/%v, want asked %v", path, match, ok, want)
		}
		if _, ok := cat.Match(filepath.Join(root, path), sensitivepath.ModeRead); ok {
			t.Errorf("reading %s asks", path)
		}
	}
}
