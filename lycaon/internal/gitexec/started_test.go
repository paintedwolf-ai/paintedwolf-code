package gitexec_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Git makes no commit without a message, so none before its start is accepted.
func TestGitGetsItsInputOnlyOnceItsStartIsAccepted(t *testing.T) {
	t.Parallel()
	refusal := errors.New("not recorded")
	// Longer than a pipe holds, so that Git has to read while it is written.
	message := "Subject\n\n" + strings.Repeat("A long line of the message.\n", 1<<14)
	for name, answer := range map[string]error{"accepted": nil, "refused": refusal} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gittest.Init(t, dir)
			gittest.Run(t, dir, "commit", "--allow-empty", "-m", "Base")
			running := false
			_, code, err := gitexec.Run(t.Context(), dir, []string{"commit", "--allow-empty", "-F", "-"}, gitexec.Opts{
				Profile: gitexec.ProfileHermetic, Identity: &gitexec.Identity{Name: "Test", Email: "test@example.com"}, Input: []byte(message),
				Started: func(pid int) error {
					process, ok := osprocess.IncarnationOf(pid)
					running = ok && process.Alive()
					return answer
				},
			})
			if !errors.Is(err, answer) || (code == 0) != (answer == nil) {
				t.Errorf("the commit ended with %d (%v)", code, err)
			}
			if !running {
				t.Error("Git was not running when its start was told")
			}
			want := message
			if answer != nil {
				want = "Base"
			}
			if got := gittest.Run(t, dir, "log", "-1", "--format=%B"); strings.TrimSpace(got) != strings.TrimSpace(want) {
				t.Errorf("the newest message has %d bytes, want %d", len(got), len(want))
			}
		})
	}
}
