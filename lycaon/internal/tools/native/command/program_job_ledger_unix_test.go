//go:build unix

package command_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// exitedLedgerJob waits for the session's one & job to end and returns its
// ledger row, or false when the ledger no longer lists it.
func exitedLedgerJob(t *testing.T, f *programFixture, handle string) (bgprocess.JobSnapshot, bool) {
	t.Helper()
	_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
	testutil.FailErr(t, "wait for & job", err)
	for _, job := range f.Background.LedgerJobs(f.Session) {
		if job.Handle == handle {
			return job, true
		}
	}
	return bgprocess.JobSnapshot{}, false
}

// onlyLedgerJob is the session's one & job, running or exited.
func onlyLedgerJob(t *testing.T, f *programFixture) string {
	t.Helper()
	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("expected one & job, ledger %+v", jobs)
	}
	return jobs[0].Handle
}

func TestBackgroundActivityPreservesClassifiedComparisonStatus(t *testing.T) {
	fixture := func(t *testing.T) *programFixture {
		return &programFixture{programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				grep := command.NativeOperation{Tool: "grep", Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
					bound, err := commandprogram.CatalogBinder{}.Bind(catalogSpec("grep"), request.Argv)
					if err != nil {
						return command.NativePrepared{}, err
					}
					return command.NativePrepared{Review: bound.Review("grep"), Invoke: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, PublicationBasis: toolcontract.NativeComparisonPublication, EffectCertainty: toolcontract.EffectNone}, nil
					}}, nil
				}}
				return map[string]command.NativeOperation{"grep": grep}
			},
		})}
	}
	for _, tc := range []struct {
		name, source string
		state        api.CommandActivityState
	}{
		{"native no-match", "grep missing file.txt &", "completed"},
		{"ordinary nonzero", "external -- /bin/sh -c 'exit 1' &", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t)
			_, err := f.call(t, t.Context(), tc.source)
			testutil.FailErr(t, "launch background job", err)
			handle := onlyLedgerJob(t, f)
			_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
			testutil.FailErr(t, "wait for background job", err)
			output, err := f.Background.Output.ReadOutput(t.Context(), f.Session, handle)
			testutil.FailErr(t, "read settled background output", err)
			if output.ExitCode == nil || *output.ExitCode != 1 || output.Activity == nil || output.Activity.State != tc.state {
				t.Fatalf("background output = %+v, want status 1 and activity %s", output, tc.state)
			}
		})
	}
}

func TestExitedJobStaysInTheLedgerUntilItsOutputIsRead(t *testing.T) {
	f := newProgramFixture(t)
	_, err := f.call(t, t.Context(), "external -- /bin/sh -c 'exit 3' &")
	testutil.FailErr(t, "launch & job", err)
	handle := onlyLedgerJob(t, f)
	job, listed := exitedLedgerJob(t, f, handle)
	if !listed || !job.Exited || job.ExitCode != 3 {
		t.Fatalf("unobserved exit missing from ledger: %+v listed=%v", job, listed)
	}
	reader := &command.CommandOutputTool{Registry: f.Background}
	_, err = reader.Run(t.Context(), map[string]any{"handle": handle}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}})
	testutil.FailErr(t, "read job output", err)
	if _, listed := exitedLedgerJob(t, f, handle); listed {
		t.Fatal("read job stayed in the ledger")
	}
}

func TestJobWaitedInTheShellNeverReachesTheLedger(t *testing.T) {
	f := newProgramFixture(t)
	out, err := f.call(t, t.Context(), "external -- /bin/sh -c 'exit 3' &\nwait $!")
	testutil.FailErr(t, "launch and wait & job", err)
	if outcome := decodeOutcome(t, out); outcome.Status != 3 {
		t.Fatalf("wait status = %d, want the job's exit", outcome.Status)
	}
	if jobs := f.Background.LedgerJobs(f.Session); len(jobs) != 0 {
		t.Fatalf("waited job listed as an unobserved exit: %+v", jobs)
	}
}
