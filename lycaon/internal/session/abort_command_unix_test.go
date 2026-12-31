//go:build unix

package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type commandTurnResult struct {
	output string
	err    error
}

// A turn blocked in a command whose shell started a never-ending job in its
// own process group, the shape of a dev server under an interactive shell:
// abort must end the job, let the turn unwind, and settle the session.
func TestAbortEndsATurnBlockedInACommand(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	mgr.SetBackgroundRegistry(reg)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	programs := programtest.New(t, programtest.Options{Session: sess.ID, Background: reg})
	pidFile := filepath.Join(programs.Dir, "job.pid")
	testutil.FailErr(t, "write script", os.WriteFile(filepath.Join(programs.Dir, "serve.sh"),
		[]byte("set -m\nsleep 1000 &\necho $! > \"$1\"\nwait\n"), 0o600))

	turnDone := make(chan commandTurnResult, 1)
	go func() {
		defer close(turnDone)
		lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
		lock.Lock()
		defer lock.Unlock()
		turnCtx, err := mgr.Runner.Execution.Attach(context.Background(), sess.ID)
		if err != nil {
			turnDone <- commandTurnResult{err: err}
			return
		}
		defer mgr.Runner.Execution.Cancel(sess.ID)
		output, err := programs.Call(t, turnCtx, "sh serve.sh "+strconv.Quote(pidFile))
		turnDone <- commandTurnResult{output: output, err: err}
	}()
	job := waitForJobPID(t, sess.ID, pidFile, turnDone)

	testutil.FailErr(t, "abort", mgr.Stops.Abort(ctx, sess.ID, "user stopped"))
	var turn commandTurnResult
	select {
	case got, ok := <-turnDone:
		if !ok {
			t.Fatal("the turn exited without returning a result")
		}
		turn = got
	case <-t.Context().Done():
		t.Fatal("the turn did not unwind after abort")
	}
	if !errors.Is(turn.err, context.Canceled) {
		t.Fatalf("turn result = %q, %v; want the cancelled command", turn.output, turn.err)
	}
	testutil.WaitFor(t, "the job exits", func() bool { return !osprocess.Alive(job) })
	got, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %q, want idle", got.Status)
	}
	if reg.HasRunning(sess.ID) {
		t.Fatal("abort left a running command handle")
	}
}

func TestAbortStopsWithoutATurnThatNeverReleases(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.Stops.SetTurnReleaseTimeout(100 * time.Millisecond)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	stuck := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
	stuck.Lock()
	testutil.FailErr(t, "abort", mgr.Stops.Abort(ctx, sess.ID, "user stopped"))
	got, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %q, want idle", got.Status)
	}
	stuck.Unlock()
	// The abandoned acquisition releases the lock once the turn does.
	testutil.WaitFor(t, "the prompt execution lock is free", func() bool {
		probe := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
		if !probe.TryLock() {
			return false
		}
		probe.Unlock()
		return true
	})
}

func waitForJobPID(t *testing.T, sessionID, path string, turnDone <-chan commandTurnResult) int {
	t.Helper()
	var pid int
	testutil.WaitFor(t, "the job writes its pid", func() bool {
		if raw, err := os.ReadFile(path); err == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && parsed > 0 {
				pid = parsed
				return true
			}
		}
		select {
		case turn, ok := <-turnDone:
			if !ok {
				t.Fatal("command turn exited before writing pid without returning a result")
			}
			t.Fatalf("command turn exited before writing pid: output=%q, err=%v", turn.output, turn.err)
		default:
		}
		return false
	})
	if members, err := lineage.SessionLaunches(sessionID); err == nil && len(members) > 0 {
		if _, ok := members[pid]; !ok {
			for member := range members {
				if member > pid {
					pid = member
				}
			}
		}
	}
	t.Cleanup(func() {
		members, err := lineage.SessionLaunches(sessionID)
		if err != nil {
			return
		}
		if _, ok := members[pid]; ok {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pid
}
