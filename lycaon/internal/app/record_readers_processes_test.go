package app

import (
	"context"
	"io"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// The app joins the recorded command with the output its host holds, and shows
// both to the session that started it alone.
func TestACommandReadsItsOwnSessionsJobsFromTheAppsState(t *testing.T) {
	database := testdbfixture.Open(t, "process-readers.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "other", testdbseed.DefaultProjectID)
	jobs := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Runs: processruns.New(database, "boot-1", func(_ context.Context, start processruns.Start) string { return start.Command }),
	})
	jobs.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() { testutil.FailErr(t, "close jobs", jobs.Lifecycle.Close(context.WithoutCancel(t.Context()))) })
	handle, err := jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "make", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, err := io.WriteString(stdout, "built\n")
			return bgprocess.ProgramJobResult{ExitCode: 3}, err
		},
	})
	testutil.FailErr(t, "start program", err)
	_, _, err = jobs.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait", err)

	host := &serveBuilder{
		sessions: &sessions.Runtime{Manager: &session.Host{Processes: &processcontrol.Service{Background: jobs}}},
		storage:  persistence.Runtime{Database: database},
	}
	for sessionID, want := range map[string][]string{"session": {"make|3|built\n"}, "other": nil} {
		readers := &recordrelations.Readers{}
		host.recordReaders().bindProcesses(t.Context(), tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID}}, readers)
		got := queryRecords(t, openAppRecords(t, readers, nil),
			`SELECT d.command, d.exit_code, o.text FROM process_details d JOIN output o ON o.task_id = d.id`)
		if !slices.Equal(got, want) {
			t.Fatalf("%s reads %q, want %q", sessionID, got, want)
		}
	}
}
