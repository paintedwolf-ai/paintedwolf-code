//go:build darwin || linux

package osprocess_test

import (
	"context"
	"errors"
	"os/exec"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAwaitEndReturnsOnlyWhenThatProcessEnded(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), "cat")
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "open input", err)
	testutil.FailErr(t, "start", cmd.Start())
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()
	running, ok := osprocess.IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatal("the process has no identity")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := running.AwaitEnd(canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("a canceled wait for a running process returned %v", err)
	}
	earlier := osprocess.Incarnation{PID: running.PID, Start: running.Start - 1}
	testutil.FailErr(t, "await a process whose number was given again", earlier.AwaitEnd(t.Context()))

	ended := make(chan error, 1)
	go func() { ended <- running.AwaitEnd(t.Context()) }()
	testutil.FailErr(t, "end the process", stdin.Close())
	testutil.FailErr(t, "await its end", <-ended)
	testutil.FailErr(t, "await it again", running.AwaitEnd(t.Context()))
}
