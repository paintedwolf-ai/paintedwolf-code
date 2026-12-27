package invariants_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
)

func TestHeldJobsPreserveStopReasons(t *testing.T) {
	doc, err := wirespec.ReadSpec(contractcheck.RepoRoot(t))
	contractcheck.FailErr(t, "read OpenAPI", err)
	enums, err := doc.Enums()
	contractcheck.FailErr(t, "read wire enums", err)
	reasons := enums["BackgroundProcessTerminationReason"]
	if len(reasons) == 0 {
		t.Fatal("wire declares no background process termination reasons")
	}
	for _, raw := range reasons {
		reason := bgprocess.TerminationReason(raw)
		// Natural exit and deadline expiry are outcomes observed by the process owner.
		if reason == bgprocess.TerminationExited || reason == bgprocess.TerminationTimedOut {
			continue
		}
		checkHeldJobStop(t, reason, true)
		checkHeldJobStop(t, reason, false)
	}
}

// Publication is synchronous inside registration. Entry into the body occurs
// after registration. These are observable boundaries on either side of the
// handoff between the program supervisor and the process registry.
func checkHeldJobStop(t *testing.T, reason bgprocess.TerminationReason, stopAtPublication bool) {
	ctx := context.Background()
	const session, program = "session", "program"
	var handle string
	var identity context.Context
	var supervisor command.ProgramSupervisor
	stop := func() {
		supervisor.StopProgram(program, reason)
		// The identity retains the live program but carries no cancellation;
		// refusal here proves that the admission gate itself has closed.
		if supervisor.AdmitChild(identity) == nil {
			t.Errorf("%s (stop at publication=%t): child admitted at Stop return", reason, stopAtPublication)
		}
		if _, _, release, err := supervisor.Hold(identity); err == nil {
			release()
			t.Errorf("%s (stop at publication=%t): hold admitted at Stop return", reason, stopAtPublication)
		}
	}
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		PublishProject: func(_ context.Context, event api.ProjectBackgroundEvent) {
			if event.Action == "started" {
				handle = event.ProcessID
				if stopAtPublication {
					stop()
				}
			}
		},
	})
	supervisor.Background = registry
	defer func() { contractcheck.FailErr(t, "close registry", registry.Lifecycle.Close(ctx)) }()
	jobs := supervisor.Jobs(session, "project")
	admitted, err := jobs.BeginProgram(ctx, command.ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: session})
	contractcheck.FailErr(t, "admit program", err)
	root := toolcontract.OperationInvocation{SessionID: session, Identity: toolcontract.ExecutionIdentity{ProgramID: program}}
	var bodyCalls int
	var workRan bool
	_, runErr := supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		identity = context.WithoutCancel(runCtx)
		_, err := supervisor.StartJob(runCtx, root, "held job", nil, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			bodyCalls++
			if jobCtx.Err() != nil {
				return toolcontract.ProducerResult{}, jobCtx.Err()
			}
			workRan = true
			if !stopAtPublication {
				stop()
			}
			return toolcontract.ProducerResult{}, jobCtx.Err()
		})
		return toolcontract.ProducerResult{}, err
	})
	_, stopped, err := registry.Lifecycle.Wait(ctx, session, handle)
	contractcheck.FailErr(t, "wait for held job", err)
	if !errors.Is(runErr, command.ErrProgramInterrupted) {
		t.Errorf("%s (stop at publication=%t): expected foreground interruption, got %v", reason, stopAtPublication, runErr)
	}
	snapshot, err := registry.Snapshot(ctx, session, handle, 0)
	contractcheck.FailErr(t, "read held job outcome", err)
	if !stopped || snapshot.TerminationReason != reason || bodyCalls != 1 || workRan == stopAtPublication {
		t.Errorf("%s (stop at publication=%t): held job stopped=%t reason=%q body calls=%d work ran=%t", reason, stopAtPublication, stopped, snapshot.TerminationReason, bodyCalls, workRan)
	}
}
