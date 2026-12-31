//go:build unix

package command_test

import (
	"context"
	"slices"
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

// onlyLedgerJob is the session's one & job, running or exited.
func onlyLedgerJob(t *testing.T, f *programFixture) string {
	t.Helper()
	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("expected one & job, ledger %+v", jobs)
	}
	return jobs[0].Handle
}

func comparisonFixture(t *testing.T) *programFixture {
	t.Helper()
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

func TestRepeatedNativeComparisonsKeepTheirStatusWithoutCountingAsFailures(t *testing.T) {
	f := comparisonFixture(t)
	f.Runtime.FailureTracker = command.NewCommandFailureTracker()
	for range 4 {
		out, err := f.call(t, t.Context(), "grep missing file.txt")
		testutil.FailErr(t, "run comparison", err)
		if outcome := decodeOutcome(t, out); outcome.State != api.CommandProgramStateCompleted || outcome.Status != 1 {
			t.Fatalf("comparison = %+v, want a completed no-match", outcome)
		}
	}
}

func TestBackgroundActivityPreservesClassifiedComparisonStatus(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		state        api.CommandActivityState
	}{
		{"native no-match", "grep missing file.txt &", "completed"},
		{"ordinary nonzero", "external -- /bin/sh -c 'exit 1' &", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := comparisonFixture(t)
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

// The call whose result shows how a job ended says so, once the job has ended.
func TestTheResultThatShowsAJobsEndSaysSo(t *testing.T) {
	f := newProgramFixture(t)
	shown := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = shown }
	out, err := f.call(t, t.Context(), "external -- /bin/sh -c 'exit 3' &\nwait $!")
	testutil.FailErr(t, "launch and wait & job", err)
	if outcome := decodeOutcome(t, out); outcome.Status != 3 || len(shown.RecordDeliveries.Ends) != 1 {
		t.Fatalf("wait status = %d with shown ends %v, want the job's exit: %s", outcome.Status, shown.RecordDeliveries.Ends, out)
	}

	f = newProgramFixture(t)
	started := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = started }
	_, err = f.call(t, t.Context(), "sleep 30 &")
	testutil.FailErr(t, "launch & job", err)
	handle := onlyLedgerJob(t, f)
	reader := &command.CommandOutputTool{Registry: f.Background}
	read := func() []string {
		t.Helper()
		result := &tools.ToolInvocationOut{}
		_, err := reader.Run(t.Context(), map[string]any{"handle": handle}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: f.Session}, Effects: tools.InvocationEffects{Out: result},
		})
		testutil.FailErr(t, "read job output", err)
		var ids []string
		for _, end := range result.RecordDeliveries.Ends {
			ids = append(ids, end.SourceID)
		}
		return ids
	}
	if running := read(); len(running) != 0 || len(started.RecordDeliveries.Ends) != 0 {
		t.Fatalf("a running job was shown as ended: %v, %v", started.RecordDeliveries.Ends, running)
	}
	_, err = f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(t, "stop job", err)
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
	testutil.FailErr(t, "wait for & job", err)
	if ended := read(); !slices.Equal(ended, []string{handle}) {
		t.Fatalf("shown ends = %v, want %s", ended, handle)
	}
}
