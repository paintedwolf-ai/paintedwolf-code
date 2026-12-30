package gitexec_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// A start that is not accepted closes the pipe just as the end of this program
// does, and Git never runs.
func TestGitRunsOnlyOnceItsStartIsAccepted(t *testing.T) {
	t.Parallel()
	refusal := errors.New("not recorded")
	message := filepath.Join(t.TempDir(), "message")
	testutil.FailErr(t, "write message", os.WriteFile(message, []byte("Recorded"), 0o600))
	for name, answer := range map[string]error{"accepted": nil, "refused": refusal} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gittest.Init(t, dir)
			gittest.Run(t, dir, "commit", "--allow-empty", "-m", "Base")
			var named osprocess.Incarnation
			_, code, err := gitexec.Run(t.Context(), dir, []string{"commit", "--allow-empty", "-F", message}, gitexec.Opts{
				Profile: gitexec.ProfileHermetic, Identity: &gitexec.Identity{Name: "Test", Email: "test@example.com"},
				Started: func(pid int) error {
					named, _ = osprocess.IncarnationOf(pid)
					return answer
				},
			})
			if !errors.Is(err, answer) || (code == 0) != (answer == nil) {
				t.Errorf("the commit ended with %d (%v)", code, err)
			}
			if named.Start == 0 {
				t.Error("no running process was named")
			}
			want := "Recorded"
			if answer != nil {
				want = "Base"
			}
			if got := gittest.Run(t, dir, "log", "-1", "--format=%B"); strings.TrimSpace(got) != want {
				t.Errorf("the newest commit is %q, want %q", got, want)
			}
		})
	}
}
