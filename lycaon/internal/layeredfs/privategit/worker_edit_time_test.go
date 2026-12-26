package privategit

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestWorkerEditImmediatelyAfterGitAdd(t *testing.T) {
	for _, engine := range []string{"system", "bundled"} {
		for _, operation := range []string{"overwrite", "replace"} {
			t.Run(engine+"/"+operation, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "file")
				write := func(name, value string) {
					t.Helper()
					testutil.FailErr(t, "write version", os.WriteFile(name, []byte(value), 0o644))
				}
				stamp := func(name string) time.Time {
					t.Helper()
					info, err := os.Stat(name)
					testutil.FailErr(t, "read time", err)
					return info.ModTime()
				}
				write(path, "initial")
				gittest.InitCommit(t, dir, "base")
				cfg, err := SanitizeGitConfig(nil)
				testutil.FailErr(t, "private defaults", err)
				write(filepath.Join(dir, ".git", "config"), string(cfg))
				git := func(args ...string) string {
					t.Helper()
					if engine == "bundled" {
						return gittest.Run(t, dir, args...)
					}
					cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
					cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_OPTIONAL_LOCKS=0"}
					out, err := cmd.CombinedOutput()
					testutil.FailErr(t, "system Git", err)
					return string(out)
				}
				write(path, "work")
				old := stamp(path)
				git("add", "file")
				if operation == "replace" {
					write(path+".new", "more")
					testutil.FailErr(t, "replace file", os.Rename(path+".new", path))
				} else {
					write(path, "more")
				}
				index, edit := stamp(filepath.Join(dir, ".git", "index")), stamp(path)
				status := git("status", "--porcelain")
				full := git("-c", "core.checkStat=default", "-c", "core.trustctime=true", "status", "--porcelain")
				staged := git("show", ":file")
				data, err := os.ReadFile(path)
				testutil.FailErr(t, "read edited file", err)
				t.Logf("old=%d index=%d edit=%d sameSecond=%v status=%q full=%q indexBytes=%q workBytes=%q", old.UnixNano(), index.UnixNano(), edit.UnixNano(), old.Unix() == edit.Unix(), status, full, staged, data)
				if staged != "work" || string(data) != "more" || status != "MM file\n" || full != "MM file\n" {
					t.Fatal("the worker's edit must be visible")
				}
			})
		}
	}
}
