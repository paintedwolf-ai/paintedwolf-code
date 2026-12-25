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

// What is typed may reach a shell at its prompt, right after a program ended, in
// a shell started from another, and while a program reads whole lines. A program
// that takes single keys has the terminal to itself, however it was started.
func TestTypedTextMayReachAShellUnlessAProgramTakesKeys(t *testing.T) {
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
				if got := reg.Terminal.MayReachShell("s1", handle); got != want {
					t.Errorf("%s: a shell may read what is typed = %v, want %v", when, got, want)
				}
			}
			// The quotes keep the marker out of the echoed command.
			atPrompt := func() { send("PS1='at-pro''mpt '\r", "at-prompt ") }
			atPrompt()
			reads("at the prompt", true)
			for _, takesKeys := range []bool{false, true} {
				for _, program := range []string{"cat", "sh -c 'cat; true'", "echo | cat - /dev/tty"} {
					mode, answer := "", "typed-to-program\r\ntyped-to-program"
					if takesKeys {
						mode, answer = "stty -icanon -echo; ", "typed-to-program"
					}
					program = mode + "printf 'sta''rted'; " + program
					send(program+"\r", "started")
					send("typed-to-program\r", answer)
					reads("while "+program+" runs", !takesKeys)
					send("\x03", "at-prompt ")
					reads("right after "+program, true)
					if takesKeys {
						send("stty icanon echo\r", "at-prompt ")
					}
				}
			}
			send(strings.Join(shell, " ")+"\r", "\n")
			atPrompt()
			reads("in an inner shell", true)
		})
	}
}
