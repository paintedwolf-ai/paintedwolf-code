package processcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
)

func TestHandlesRunningHoldsUntilTerminalReportPublishesAndEmitsValueFreePhase(t *testing.T) {
	f := &completionFixture{}
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	service := newCompletionFixtureService(t, f)
	service.Background = bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{Runs: service.Runs})
	t.Cleanup(func() { _ = service.Background.Lifecycle.Close(context.Background()) })

	var mu sync.Mutex
	var phases []awaitstore.PhaseRecord
	phaseCtx := awaittest.CapturePhases(t, func(rec awaitstore.PhaseRecord) {
		mu.Lock()
		phases = append(phases, rec)
		mu.Unlock()
	})

	const secretOutput = "private-stdout-payload-7711"
	handle, err := service.Background.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session",
		Run: func(_ context.Context, out, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(out, secretOutput)
			return ProgramJobResultZero(), nil
		},
	})
	testutil.FailErr(t, "start program", err)
	_, _, err = service.Background.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait program exit", err)

	// Process exited, but HandleCommandCompletion has not published its report yet.
	if !service.HandlesRunning("session", nil) || !service.HandlesRunning("session", []string{handle}) {
		t.Fatal("finished job with unpublished report allowed cycle to close prematurely")
	}
	if _, ok := service.Report("session", handle); ok {
		t.Fatal("report marked published before HandleCommandCompletion")
	}

	finishedAt := time.Now().UTC().Add(-10 * time.Millisecond)
	service.HandleCommandCompletion(phaseCtx, bgprocess.Completion{
		SessionID:         "session",
		Handle:            handle,
		Attempt:           1,
		OriginTool:        "command",
		ToolCallID:        "call-34",
		TerminationReason: bgprocess.TerminationExited,
		FinishedAt:        finishedAt,
		Tail:              secretOutput,
	})
	if _, ok := service.Report("session", handle); !ok {
		t.Fatal("terminal report was not stored")
	}
	testdbseed.InsertSession(t, service.database, "another-session", testdbseed.DefaultProjectID)
	for i := range 257 {
		later := fmt.Sprintf("later-%d", i)
		_, err := service.database.ExecContext(t.Context(), `
			INSERT INTO command_completions
				(session_id, handle, occurrence_id, outcome, code, digest, finished_at, published_at)
			VALUES ('another-session', ?, 'later', 'satisfied', '', '', '', '')
		`, later)
		testutil.FailErr(t, "seed later completion", err)
	}
	if service.HandlesRunning("session", nil) {
		t.Fatal("later completions hid the published report and held the wait open")
	}
	restarted := New(service.database, f, f, f, f)
	got, known, err := restarted.ProcessCompletion(t.Context(), "session", handle)
	testutil.FailErr(t, "read completion after rebuilding the service", err)
	if !known || got.Handle != handle || got.Outcome != "satisfied" {
		t.Fatalf("restarted completion = %+v, known=%v", got, known)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.ContainsFunc(phases, func(rec awaitstore.PhaseRecord) bool {
		return rec.Phase == "process_report_published" && rec.Handle == handle
	}) {
		t.Fatalf("expected a process_report_published phase record for %q; got %+v", handle, phases)
	}
	raw, mErr := json.Marshal(phases)
	testutil.FailErr(t, "marshal phases", mErr)
	if strings.Contains(string(raw), secretOutput) {
		t.Fatalf("phase record leaked command output: %s", string(raw))
	}
}

// A terminal is not among the recorded runs, and its end is still found by
// whoever asks after it.
func TestTheEndOfATerminalIsFoundAfterwards(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	f := &completionFixture{}
	service := newCompletionFixtureService(t, f)
	service.Background = bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{Runs: service.Runs, Complete: service.HandleCommandCompletion})
	t.Cleanup(func() { _ = service.Background.Lifecycle.Close(context.Background()) })
	dir := t.TempDir()
	script := filepath.Join(dir, "once.sh")
	testutil.FailErr(t, "write script", os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	handle, err := service.Background.Terminal.StartPTY(t.Context(), "session", "", testdbseed.DefaultProjectID, hostcmd.Request{
		Launch: exec.HostLaunch("terminal end test"), ProjectDir: dir, Stages: []exec.Stage{{Name: script}},
	}, hostcmd.NewRunner(), exec.WinSize{}, confine.SpawnFacts{})
	testutil.FailErr(t, "open terminal", err)
	_, _, err = service.Background.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait for the terminal", err)

	if service.HandlesRunning("session", []string{handle}) {
		t.Error("an ended terminal still counts as running")
	}
	for name, reader := range map[string]*Service{"this process": service, "a later process": New(service.database, f, f, f, f)} {
		if got, known, err := reader.ProcessCompletion(t.Context(), "session", handle); err != nil || !known || got.Handle != handle {
			t.Errorf("%s reads %+v, known=%v, err=%v", name, got, known, err)
		}
	}
}

func TestProcessReportIsSavedByALaterPass(t *testing.T) {
	f := &completionFixture{}
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	service := newCompletionFixtureService(t, f)
	service.SetWatches(watch.NewStore(service.database, testutil.NewFakeClock(time.Now()), watch.ProjectRootAuthority(service.database)))

	_, err := service.database.ExecContext(t.Context(), `
		CREATE TRIGGER fail_command_completions_insert
		BEFORE INSERT ON command_completions
		BEGIN
			SELECT RAISE(ABORT, 'simulated db failure');
		END;
	`)
	testutil.FailErr(t, "install failing trigger", err)
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID: "session", Handle: "handle", Attempt: startRun(t, service, "handle"), OriginTool: "command", ToolCallID: "call",
		TerminationReason: bgprocess.TerminationExited, FinishedAt: time.Now().UTC(),
	})
	if _, ok := service.Report("session", "handle"); ok {
		t.Fatal("report saved while the store refused it")
	}

	_, err = service.database.ExecContext(t.Context(), `DROP TRIGGER fail_command_completions_insert;`)
	testutil.FailErr(t, "drop failing trigger", err)
	service.watches.AskAgain(t.Context())
	if _, ok := service.Report("session", "handle"); !ok {
		t.Fatal("a later pass did not save the held report")
	}
}

func ProgramJobResultZero() bgprocess.ProgramJobResult {
	return bgprocess.ProgramJobResult{ExitCode: 0}
}
