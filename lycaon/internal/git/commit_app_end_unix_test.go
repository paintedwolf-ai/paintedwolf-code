//go:build unix

package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

const committingAppEnv = "PW_TEST_COMMITTING_APP"

// TestCommittingAppProcess plays the app, not a test.
func TestCommittingAppProcess(t *testing.T) {
	repo := os.Getenv(committingAppEnv)
	if repo == "" {
		return
	}
	self, err := os.Executable()
	testutil.FailErr(t, "find this program", err)
	testutil.FailErr(t, "start companion", lyexec.StartReaper(self, lyexec.ReaperCommand))
	effect, finish, err := gitstate.BeginMutation(t.Context(), repo, nil)
	testutil.FailErr(t, "begin", err)
	defer finish()
	out, code, err := gitexec.Change(effect, repo, []string{"commit", "--allow-empty", "-F", filepath.Join(filepath.Dir(repo), "message")}, hermeticOpts(0))
	t.Fatalf("the commit ended by itself: %s (%d, %v)", out, code, err)
}

// A commit under way ends with the app, however the app ends, so it cannot move
// the branch after the next start has looked.
func TestACommitEndsWithTheApp(t *testing.T) {
	t.Parallel()
	s := newChangeScene(t)
	head := gittest.Run(t, s.repo, "rev-parse", "HEAD")
	message := filepath.Join(s.root, "message")
	testutil.FailErr(t, "create pipe", unix.Mkfifo(message, 0o600))
	self, err := os.Executable()
	testutil.FailErr(t, "find this program", err)
	app := exec.CommandContext(t.Context(), self, "-test.run=^TestCommittingAppProcess$")
	app.Env = append(os.Environ(), committingAppEnv+"="+s.repo, "TMPDIR="+t.TempDir())
	testutil.FailErr(t, "start app", app.Start())

	// Without waiting it opens only once Git reads its message from it.
	var pipe *os.File
	testutil.WaitFor(t, "the commit is under way", func() bool {
		pipe, err = os.OpenFile(message, os.O_WRONLY|unix.O_NONBLOCK, 0)
		return err == nil
	})
	defer func() { _ = pipe.Close() }()
	testutil.FailErr(t, "end app by force", app.Process.Kill())
	_ = app.Wait()
	// Writing fails once nobody reads any more, so only when Git is gone.
	testutil.WaitFor(t, "the commit ends", func() bool {
		_, err := pipe.WriteString("Late\n")
		return err != nil
	})
	if got := gittest.Run(t, s.repo, "rev-parse", "HEAD"); got != head {
		t.Errorf("the branch moved to %s after the app was gone", got)
	}
}
