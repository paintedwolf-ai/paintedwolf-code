//go:build unix

package exec

import (
	"context"
	"io"
	"os/exec"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOwnedCancellationPreservesAnUnrelatedProcess(t *testing.T) {
	unrelated := exec.Command("cat")
	stdin, err := unrelated.StdinPipe()
	testutil.FailErr(t, "unrelated stdin pipe", err)
	stdout, err := unrelated.StdoutPipe()
	testutil.FailErr(t, "unrelated stdout pipe", err)
	if err := unrelated.Start(); err != nil {
		testutil.FailErr(t, "start unrelated process fixture", err)
	}
	reaped := false
	defer func() {
		_ = stdin.Close()
		if !reaped {
			_ = unrelated.Process.Kill()
			_ = unrelated.Wait()
		}
	}()
	unrelatedInc, ok := osprocess.IncarnationOf(unrelated.Process.Pid)
	if !ok {
		t.Fatal("unrelated fixture identity unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	owned, cleanup, err := PrepareCommand(ctx, "sleep", []string{"30"}, ExecOpts{Launch: HostLaunch("synthetic cancellation fixture")})
	if err != nil {
		testutil.FailErr(t, "prepare owned cancellation command", err)
	}
	defer cleanup()
	if err := RunInOwnGroup(t.Context(), owned); err == nil {
		t.Fatal("canceled owned process reported success")
	}
	if ctx.Err() == nil {
		t.Fatal("owned process exited before cancellation")
	}
	if got := osprocess.StateOf(unrelatedInc); got != osprocess.StateRunning {
		t.Fatalf("unrelated fixture state after cancellation = %v, want StateRunning", got)
	}
	const probe = "still-responsive\n"
	_, err = io.WriteString(stdin, probe)
	testutil.FailErr(t, "write probe to unrelated process", err)
	testutil.FailErr(t, "close unrelated stdin", stdin.Close())

	replyCh := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		data, readErr := io.ReadAll(stdout)
		replyCh <- struct {
			data []byte
			err  error
		}{data: data, err: readErr}
	}()
	select {
	case reply := <-replyCh:
		testutil.FailErr(t, "read probe reply from unrelated process", reply.err)
		if string(reply.data) != probe {
			t.Fatalf("unrelated fixture reply = %q, want %q", string(reply.data), probe)
		}
	case <-t.Context().Done():
		t.Fatal("unrelated fixture did not reply after owned cancellation")
	}
	reaped = true
	testutil.FailErr(t, "unrelated fixture clean exit", unrelated.Wait())
}
