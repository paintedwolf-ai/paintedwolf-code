package bgprocess_test

import (
	"context"
	"errors"
	"io"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBeginSessionDeletionAdmitsReviewedSetAndFencesNewStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep/true fixtures are unix-oriented")
	}
	reg := newTestRegistry(t, bgprocess.Config{
		MaxBackground: 4,
		MaxAwaited:    4,
		MaxRecent:     4,
	}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	runner := hostcmd.NewRunner()
	dir := t.TempDir()

	startSleep := func(sessionID, label, seconds string) (string, error) {
		return reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
			SessionID: sessionID,
			ProjectID: "proj-1",
			Runner:    runner,
			Mode:      bgprocess.JobModeBackground,
			Request: hostcmd.Request{
				Launch:     exec.HostLaunch(label),
				ProjectDir: dir,
				Stages:     []exec.Stage{{Name: "sleep", Args: []string{seconds}}},
			},
		})
	}

	pA, err := startSleep("chat-a", "chat-a bg", "30")
	testutil.FailErr(t, "start pA", err)
	pOther, err := startSleep("chat-other", "chat-other bg", "29")
	testutil.FailErr(t, "start pOther", err)

	// Unconfirmed running process in chat-a must fail without leaving a fence behind.
	if release, err := reg.BeginSessionDeletion([]string{"chat-a"}, true, nil); !errors.Is(err, bgprocess.ErrSessionBackgroundChanged) {
		if release != nil {
			release()
		}
		t.Fatalf("BeginSessionDeletion(empty expected) error = %v, want ErrSessionBackgroundChanged", err)
	}

	// Unrelated running process in chat-other must not block chat-a when pA is confirmed.
	release, err := reg.BeginSessionDeletion([]string{"chat-a"}, true, map[string]struct{}{pA: {}})
	testutil.FailErr(t, "BeginSessionDeletion(confirmed pA)", err)

	// While deletion fence is held, new starts in chat-a are rejected, while chat-other still admits work.
	if _, err := startSleep("chat-a", "blocked during delete", "28"); !errors.Is(err, bgprocess.ErrTeardownInProgress) {
		t.Fatalf("StartPipeline during fence error = %v, want ErrTeardownInProgress", err)
	}
	pOther2, err := startSleep("chat-other", "chat-other still open", "27")
	testutil.FailErr(t, "start pOther2 while chat-a fenced", err)
	_ = pOther
	_ = pOther2

	release()

	// Uncertain/legacy mode (checkExpected=false) admits even with running processes and still fences new starts.
	releaseUncertain, err := reg.BeginSessionDeletion([]string{"chat-a"}, false, nil)
	testutil.FailErr(t, "BeginSessionDeletion(uncertain)", err)
	if _, err := startSleep("chat-a", "blocked during uncertain delete", "26"); !errors.Is(err, bgprocess.ErrTeardownInProgress) {
		t.Fatalf("StartPipeline during uncertain fence error = %v, want ErrTeardownInProgress", err)
	}
	releaseUncertain()

	// Stopping pA allows reviewed admission with either {pA} (already exited) or empty expected set.
	_, err = reg.Lifecycle.Stop("chat-a", pA, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(t, "stop pA", err)
	releaseExited, err := reg.BeginSessionDeletion([]string{"chat-a"}, true, map[string]struct{}{pA: {}})
	testutil.FailErr(t, "BeginSessionDeletion(confirmed exited pA)", err)
	releaseExited()
}

func TestBeginSessionDeletionRejectsUnconfirmedTerminalAndProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pty/sleep fixtures are unix-oriented")
	}
	reg := newTestRegistry(t, bgprocess.Config{
		MaxBackground: 4,
		MaxAwaited:    4,
		MaxRecent:     4,
	}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	runner := hostcmd.NewRunner()
	dir := t.TempDir()

	// 1. Terminal (PTY) started after approval must reject reviewed deletion with empty expected set.
	ptyHandle, err := reg.Terminal.StartPTY(
		t.Context(),
		"chat-pty",
		"",
		"proj-1",
		hostcmd.Request{
			Launch:     exec.HostLaunch("chat-pty terminal"),
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
		runner,
		exec.WinSize{},
		confine.SpawnFacts{},
	)
	testutil.FailErr(t, "start PTY", err)
	defer func() { _, _ = reg.Terminal.ClosePTY("chat-pty", ptyHandle) }()

	if release, err := reg.BeginSessionDeletion([]string{"chat-pty"}, true, nil); !errors.Is(err, bgprocess.ErrSessionBackgroundChanged) {
		if release != nil {
			release()
		}
		t.Fatalf("BeginSessionDeletion(unconfirmed PTY) error = %v, want ErrSessionBackgroundChanged", err)
	}
	releasePTY, err := reg.BeginSessionDeletion([]string{"chat-pty"}, true, map[string]struct{}{ptyHandle: {}})
	testutil.FailErr(t, "BeginSessionDeletion(confirmed PTY)", err)
	releasePTY()

	// 2. Background program started after approval must reject reviewed deletion with empty expected set.
	progHandle, err := reg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:   "chat-prog",
		ProjectID:   "proj-1",
		CommandLine: "long-program",
		Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			<-ctx.Done()
			return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
		},
	})
	testutil.FailErr(t, "start program", err)

	if release, err := reg.BeginSessionDeletion([]string{"chat-prog"}, true, nil); !errors.Is(err, bgprocess.ErrSessionBackgroundChanged) {
		if release != nil {
			release()
		}
		t.Fatalf("BeginSessionDeletion(unconfirmed program) error = %v, want ErrSessionBackgroundChanged", err)
	}
	releaseProg, err := reg.BeginSessionDeletion([]string{"chat-prog"}, true, map[string]struct{}{progHandle: {}})
	testutil.FailErr(t, "BeginSessionDeletion(confirmed program)", err)
	releaseProg()
}
