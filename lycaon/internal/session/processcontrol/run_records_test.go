package processcontrol

import (
	"context"
	"database/sql"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A started job already has its row, and the row holds only screened text,
// also while screening is not available.
func TestStartedJobsHaveScreenedRunRecords(t *testing.T) {
	const secret = "private-run-value-4821"
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	for _, tc := range []struct {
		name      string
		projector *captureprojection.Projector
		// shown is a part of the command that screening leaves in place.
		shown string
	}{
		{"screened", captureprojection.New(matcher, nil), "deploy"},
		{"screening unavailable", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := newCompletionFixtureService(t, &completionFixture{})
			service.Background = bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{Runs: service.Runs})
			service.Background.Output.SetCaptureProjector(tc.projector)
			t.Cleanup(func() {
				testutil.FailErr(t, "close processes", service.Background.Lifecycle.Close(context.Background()))
			})
			command := "deploy --token " + secret
			job, err := service.Background.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
				SessionID: "session", CommandLine: command,
				Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
					<-ctx.Done()
					return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
				},
			})
			testutil.FailErr(t, "start program", err)
			var stored string
			var ended bool
			testutil.FailErr(t, "read run", service.database.QueryRowContext(t.Context(),
				"SELECT command, outcome IS NOT NULL FROM process_runs WHERE handle = ?", job).Scan(&stored, &ended))
			if ended || strings.Contains(stored, secret) || !strings.Contains(stored, tc.shown) || stored == "" {
				t.Fatalf("run %s: ended=%t command=%q", job, ended, stored)
			}
		})
	}
}

// The ledger lists a command that exited until its session was shown the end,
// also when a person has read its output.
func TestLedgerListsAnExitUntilItsSessionWasShownIt(t *testing.T) {
	service := newCompletionFixtureService(t, &completionFixture{})
	service.Background = bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{Runs: service.Runs})
	t.Cleanup(func() {
		testutil.FailErr(t, "close processes", service.Background.Lifecycle.Close(context.Background()))
	})
	handle, err := service.Background.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "make",
		Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
			return bgprocess.ProgramJobResult{ExitCode: 3}, nil
		},
	})
	testutil.FailErr(t, "start program", err)
	_, _, err = service.Background.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait for program", err)
	_, err = service.GetBackgroundProcessOutput(t.Context(), "session", handle)
	testutil.FailErr(t, "read output as a person", err)
	for range 2 {
		if jobs := service.LedgerJobs("session"); len(jobs) != 1 || jobs[0].Handle != handle || !jobs[0].Exited || jobs[0].ExitCode != 3 {
			t.Fatalf("ledger = %+v, want the exit of %s", jobs, handle)
		}
	}
	_, err = service.database.ExecContext(t.Context(), `ALTER TABLE owed_results RENAME TO unreadable_results`)
	testutil.FailErr(t, "make the owed results unreadable", err)
	if jobs := service.LedgerJobs("session"); len(jobs) != 1 || jobs[0].Handle != handle {
		t.Fatalf("ledger = %+v while the owed results cannot be read, want the exit of %s", jobs, handle)
	}
	_, err = service.database.ExecContext(t.Context(), `ALTER TABLE unreadable_results RENAME TO owed_results`)
	testutil.FailErr(t, "make the owed results readable", err)
	testutil.FailErr(t, "show the end", db.InTx(t.Context(), service.database, db.New(service.database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := owedresults.CloseSourcesTx(t.Context(), tx, "session", owedresults.ClosedByRead, "message",
			map[owedresults.Kind][]string{owedresults.KindProcess: {handle}})
		return err
	}))
	if jobs := service.LedgerJobs("session"); len(jobs) != 0 {
		t.Fatalf("a shown exit stayed in the ledger: %+v", jobs)
	}
}
