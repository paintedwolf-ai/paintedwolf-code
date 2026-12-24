package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/howl/shell"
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

// A condition that excludes no output changes nothing in what a query says
// about completeness, whether the output is whole, partly dropped or begins a
// character that is not finished.
func TestAConditionThatExcludesNothingKeepsCompleteness(t *testing.T) {
	database := testdbfixture.Open(t, "process-readers.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	config := bgprocess.DefaultConfig()
	config.RingBufferBytes = 64
	jobs := bgprocess.NewRegistry(config, bgprocess.Hooks{
		Runs: processruns.New(database, "boot-1", func(_ context.Context, start processruns.Start) string { return start.Command }),
	})
	jobs.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() { testutil.FailErr(t, "close jobs", jobs.Lifecycle.Close(context.WithoutCancel(t.Context()))) })
	host := &serveBuilder{
		sessions: &sessions.Runtime{Manager: &session.Host{Processes: &processcontrol.Service{Background: jobs}}},
		storage:  persistence.Runtime{Database: database},
	}
	readers := &recordrelations.Readers{}
	host.recordReaders().bindProcesses(t.Context(), tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}}, readers)
	coverage := func(query string) []recordrelations.CoverageEntry {
		result, err := shell.Run(t.Context(), shell.Invocation{
			Args: []string{"records.db", query}, Broker: &appRecordsTestBroker{readers: readers}, Budget: appRecordsTestBudget{},
			OperationID: "read", Stdout: io.Discard, Stderr: io.Discard,
		})
		testutil.FailErr(t, query, err)
		return result.Coverage
	}
	for name, tc := range map[string]struct {
		output string
		whole  bool
	}{
		"whole":                {"built\n", true},
		"dropped":              {strings.Repeat("line\n", 40), false},
		"unfinished character": {"up\n" + "漢"[:2], false},
	} {
		t.Run(name, func(t *testing.T) {
			wrote, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			handle, err := jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
				SessionID: "session", CommandLine: "serve", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
					var failed error
					for line := range strings.SplitAfterSeq(tc.output, "\n") {
						_, err := io.WriteString(stdout, line)
						failed = errors.Join(failed, err)
					}
					close(wrote)
					<-release
					return bgprocess.ProgramJobResult{}, failed
				},
			})
			testutil.FailErr(t, "start program", err)
			<-wrote
			query := fmt.Sprintf("SELECT text FROM output WHERE task_id = '%s'", handle)
			want := coverage(query)
			if tc.whole != (len(want) == 0) {
				t.Fatalf("coverage = %+v, want none exactly for whole output", want)
			}
			for _, condition := range []string{
				"offset >= 0", "offset > -1", "offset >= -5", "end_offset >= 0", "end_offset > 0", "end_offset >= 1", "end_offset > -5",
				"seq >= 0", "seq > 0", "seq >= 1", "seq > -5",
			} {
				if got := coverage(query + " AND " + condition); !slices.Equal(got, want) {
					t.Errorf("%s: coverage = %+v, want %+v", condition, got, want)
				}
			}
		})
	}
}
