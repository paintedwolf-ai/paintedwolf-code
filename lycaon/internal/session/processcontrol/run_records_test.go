package processcontrol

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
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
