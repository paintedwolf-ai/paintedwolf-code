package bgprocess

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
)

// At its prompt a shell reads the terminal, also right after a program ended
// and when it was started from another shell. While a program runs, that
// program does, however it was started.
func TestShellReadsTheTerminalAtItsPromptOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	for _, shell := range [][]string{{"bash", "--norc", "--noprofile", "-i"}, {"zsh", "-f", "-i"}, {"sh", "-i"}} {
		t.Run(shell[0], func(t *testing.T) {
			if _, err := exec.LookPath(shell[0]); err != nil {
				t.Skipf("%s is not installed", shell[0])
			}
			reg := newTestRegistry(t, DefaultConfig(), Hooks{})
			handle, err := reg.Terminal.StartPTY(context.Background(), "s1", "", "p1", hostcmd.Request{
				Launch: lycexec.HostLaunch("bgprocess pty test"), ProjectDir: t.TempDir(),
				Stages: []lycexec.Stage{{Name: shell[0], Args: shell[1:]}},
			}, hostcmd.NewRunner(), lycexec.WinSize{}, confine.SpawnFacts{})
			testutil.FailErr(t, "StartPTY", err)
			defer func() { _, _ = reg.Terminal.ClosePTY("s1", handle) }()

			send := func(input, marker string) {
				t.Helper()
				testutil.FailErr(t, "type "+input, reg.Terminal.WritePTY("s1", handle, []byte(input)))
				var seen strings.Builder
				testutil.WaitFor(t, "the terminal shows "+marker, func() bool {
					res, err := reg.Terminal.ReadPTY(t.Context(), "s1", handle, PTYReadOpts{Idle: 20 * time.Millisecond, Timeout: 250 * time.Millisecond})
					seen.WriteString(res.Text)
					return err == nil && strings.Contains(seen.String(), marker)
				})
			}
			reads := func(when string, want bool) {
				t.Helper()
				if got := reg.Terminal.ShellReads("s1", handle); got != want {
					t.Errorf("%s: a shell reads the terminal = %v, want %v", when, got, want)
				}
			}
			// The quotes keep the marker out of the echoed command.
			atPrompt := func() { send("PS1='at-pro''mpt '\r", "at-prompt ") }
			atPrompt()
			reads("at the prompt", true)
			for _, program := range []string{"cat", "sh -c 'cat; true'", "echo | cat - /dev/tty"} {
				send(program+"\r", "\n")
				send("typed-to-program\r", "typed-to-program\r\ntyped-to-program")
				reads("while "+program+" runs", false)
				send("\x04", "at-prompt ")
				reads("right after "+program, true)
			}
			send(strings.Join(shell, " ")+"\r", "\n")
			atPrompt()
			reads("in an inner shell", true)
		})
	}
}
