//go:build darwin || linux

package commands

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestIndependentBackgroundRefusalRaisesOneFutureReview(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	testutil.FailErr(t, "require confined command execution", confine.RequireApplied(confine.Enforcing()))
	host := newProgramHost(t, gate.PostureBalanced)
	outside := fspath.CanonicalPath(outsideCommandFolder(t))
	target := filepath.Join(outside, "writer-output")
	line := `external -- /bin/sh -c 'read line < gate.fifo; printf attempted > "$1"' background-probe '` + target + `' & printf 'background-started\n'`
	s := host.program(t, line, "")
	fifo := filepath.Join(s.dir, "gate.fifo")
	testutil.FailErr(t, "create job barrier", unix.Mkfifo(fifo, 0o600))

	runCommandWithApprovals(t, s)
	started := decodeProgramOutcomeFromToolResult(t, rawToolResult(t, s.h, s.session, "program-1"))
	if started.ProgramID == "" || started.State != "running" || started.Status != 0 || started.Stdout != "background-started\n" {
		t.Fatalf("the foreground did not return after starting its job: %+v", started)
	}

	processes := s.h.Sessions.Manager.Processes
	jobs := processes.Background
	active := jobs.ActiveJobs(s.session)
	if len(active) != 1 {
		t.Fatalf("the foreground must leave one job at the barrier: %+v", active)
	}
	handle := active[0].Handle

	var writer int
	testutil.WaitFor(t, "background command holds the barrier", func() bool {
		var err error
		writer, err = unix.Open(fifo, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENXIO) {
			return false
		}
		testutil.FailErr(t, "open job barrier", err)
		return true
	})
	_, writeErr := unix.Write(writer, []byte("go\n"))
	closeErr := unix.Close(writer)
	testutil.FailErr(t, "release background command", errors.Join(writeErr, closeErr))

	exit, stopped, err := jobs.Lifecycle.Wait(t.Context(), s.session, handle)
	testutil.FailErr(t, "wait for background job settlement", err)
	settled, err := jobs.Output.ReadCommandOutput(t.Context(), s.session, handle, 0)
	testutil.FailErr(t, "read settled background output", err)
	if exit == 0 || stopped || settled.Output.Running {
		t.Fatalf("background command must fail on its refused write: exit=%d stopped=%t output=%+v", exit, stopped, settled.Output)
	}
	witness := settled.Confinement.Refusals()
	if !settled.Confinement.Boundary.Applied || !slices.ContainsFunc(witness.With(confine.RecoverWriteRoot), func(refusal confine.SandboxRefusal) bool {
		return refusal.Target == target
	}) {
		t.Fatalf("background failure is missing a recorded write-root refusal for %s: witness=%+v output=%+v", target, witness, settled.Output)
	}
	kind := wire.CheckpointKindToolApproval
	cards, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
	testutil.FailErr(t, "list path reviews after settlement", err)
	if len(cards) != 1 || cards[0].ToolApproval == nil {
		t.Fatalf("path reviews = %+v, want one card: witness=%+v output=%+v", cards, witness, settled.Output)
	}
	subjects := cards[0].ToolApproval.Plan.PathSubjects
	if len(subjects) != 1 || subjects[0].Path != target || subjects[0].Access != wire.ApprovalPathAccessWrite {
		t.Fatalf("review path subjects = %+v, want the refused write", subjects)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("the refused write changed the host: %v", err)
	}
}
