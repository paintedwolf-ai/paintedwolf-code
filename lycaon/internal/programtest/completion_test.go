package programtest_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgramCompletionPreservesStreamsAndReceiptAcrossHandoff(t *testing.T) {
	for _, continueJob := range []bool{false, true} {
		t.Run(fmt.Sprintf("continued=%t", continueJob), func(t *testing.T) {
			f := programtest.New(t, programtest.Options{})
			clock := programtest.NewManualClock()
			f.Runtime.Clock = clock
			attached := make(chan struct{})
			signal := sync.OnceFunc(func() { close(attached) })
			f.Background.Output.SetWatchOutputHook(t.Context(), func(context.Context, string, string) { signal() })
			f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
				fmt.Fprint(ports.Streams.Output, "first\n")
				fmt.Fprint(ports.Streams.Error, "warning\n")
				if continueJob {
					clock.Advance(toolcontract.ProgramInlineWait)
					// The first retained output proves the background job has taken over.
					select {
					case <-attached:
					case <-ctx.Done():
						return commandprogram.ProgramOutcome{}, ctx.Err()
					}
				}
				fmt.Fprint(ports.Streams.Error, "failure\n")
				fmt.Fprint(ports.Streams.Output, "last\n")
				return commandprogram.ProgramOutcome{Status: 7}, nil
			}

			got, continued := f.RunToCompletion(t, "build; report")
			if continued != continueJob || got.Stdout != "first\nlast\n" || got.Stderr != "warning\nfailure\n" {
				t.Fatalf("continued=%t stdout=%q stderr=%q", continued, got.Stdout, got.Stderr)
			}
			projection, err := f.Recorder.ProjectProgram(t.Context(), f.Session, got.ProgramID, 1)
			testutil.FailErr(t, "read settled program", err)
			receipt := projection.Program
			if got.State != api.CommandProgramStateCompleted || got.Status != 7 || receipt.State != got.State ||
				receipt.StatusCode == nil || *receipt.StatusCode != got.Status || got.DetailRef != projection.DetailReference {
				t.Fatalf("completion %+v disagrees with receipt %+v", got, receipt)
			}
		})
	}
}

func TestProgramCompletionPreservesRefusalAcrossHandoff(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	f.Runtime.Executor.Rejections.SetRejectFormatter(guidance.NewStaticRejectFormatter(hints))
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	attached := make(chan struct{})
	signal := sync.OnceFunc(func() { close(attached) })
	f.Background.Output.SetWatchOutputHook(t.Context(), func(context.Context, string, string) { signal() })
	f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		fmt.Fprint(ports.Streams.Error, "before handoff\n")
		clock.Advance(toolcontract.ProgramInlineWait)
		select {
		case <-attached:
		case <-ctx.Done():
			return commandprogram.ProgramOutcome{}, ctx.Err()
		}
		reject := &toolrejection.ToolReject{
			Code: policycode.GitObjectsNotKept,
			Data: map[string]any{
				"command":                     "git switch",
				"git_command_succeeded":       true,
				"git_head":                    "0123456789abcdef",
				"git_objects_not_copied":      true,
				"git_too_many_ref_name_parts": true,
				"limit":                       64,
			},
		}
		return commandprogram.ProgramOutcome{
			Status: 1,
			Stop: &commandprogram.HostStop{
				Kind:   commandprogram.StopAuthority,
				Result: toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerRefused, StopCode: policycode.GitObjectsNotKept},
			},
		}, reject
	}

	got, continued := f.RunToCompletion(t, "git switch -c deep")
	if !continued {
		t.Fatal("expected program to continue into background before refusal")
	}
	if got.Refusal == nil || got.Refusal.Code != policycode.GitObjectsNotKept.String() {
		t.Fatalf("continued refusal = %+v, want %s", got.Refusal, policycode.GitObjectsNotKept)
	}
	if !strings.Contains(got.Refusal.Feedback, "0123456789abcdef") {
		t.Fatalf("continued refusal feedback %q does not include commit head", got.Refusal.Feedback)
	}
}
