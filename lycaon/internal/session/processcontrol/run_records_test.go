package processcontrol

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A returned handle already has its row, and the row holds only screened text,
// also while screening is not available.
func TestReturnedHandlesHaveScreenedRunRecords(t *testing.T) {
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
			service.Held = heldcall.New(nil, nil, service.Runs)
			t.Cleanup(func() {
				testutil.FailErr(t, "close held calls", service.Held.Close(context.Background()))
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
			held, err := service.Held.Run(t.Context(), heldcall.Spec{
				SessionID: "session", Tool: "fetch_url", DisplayTitle: command, Budget: time.Millisecond,
			}, func(ctx context.Context) heldcall.Settled {
				<-ctx.Done()
				return heldcall.Settled{Outcome: api.ToolResultOutcomeError}
			})
			testutil.FailErr(t, "hold call", err)
			for _, handle := range []string{job, held.Handle} {
				var stored, phase string
				testutil.FailErr(t, "read run of "+handle, service.database.QueryRowContext(t.Context(),
					"SELECT command, phase FROM process_runs WHERE handle = ?", handle).Scan(&stored, &phase))
				if phase != "running" || strings.Contains(stored, secret) || !strings.Contains(stored, tc.shown) || stored == "" {
					t.Fatalf("run %s: phase=%q command=%q", handle, phase, stored)
				}
			}
		})
	}
}
