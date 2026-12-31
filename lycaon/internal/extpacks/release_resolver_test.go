package extpacks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func runPackGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writePackTag(t *testing.T, repo, id, version, tag string) {
	t.Helper()
	manifest := "manifest_version: 1\nid: " + id + "\nname: fixture\nversion: " + version + "\ncompatibility:\n  extension_api: ^1.0.0\n"
	testutil.FailErr(t, "write extension.yaml", os.WriteFile(filepath.Join(repo, "extension.yaml"), []byte(manifest), 0o644))
	runPackGit(t, repo, "add", "extension.yaml")
	runPackGit(t, repo, "commit", "-m", "release "+tag)
	runPackGit(t, repo, "tag", tag)
}

func TestResolveReleaseGraphCleansUpClonesOnError(t *testing.T) {
	repo := t.TempDir()
	runPackGit(t, repo, "init")
	runPackGit(t, repo, "config", "user.email", "test@example.com")
	runPackGit(t, repo, "config", "user.name", "Test")
	runPackGit(t, repo, "config", "commit.gpgsign", "false")
	writePackTag(t, repo, "acme/one", "1.0.0", "v1.0.0")
	writePackTag(t, repo, "acme/two", "2.0.0", "v2.0.0")

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMP", tmp)

	_, _, err := resolveReleaseGraph(t.Context(), "file://"+repo, "*", "")
	if err == nil || !strings.Contains(err.Error(), "source publishes multiple pack ids") {
		t.Fatalf("resolveReleaseGraph err = %v, want multiple pack ids error", err)
	}
	leaked, globErr := filepath.Glob(filepath.Join(tmp, "lycaon-pack-*"))
	testutil.FailErr(t, "glob temp clones", globErr)
	if len(leaked) != 0 {
		t.Fatalf("failed resolveReleaseGraph leaked clones: %v", leaked)
	}
}
