package command

import (
	"context"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/observability/cmddiag"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func observeProgramActivities(ctx context.Context, recorder *invocation.SQLRecorder, tc tools.ToolContext) context.Context {
	diagEnabled := cmddiag.Enabled()
	if tc.Effects.ReportProgress == nil && !diagEnabled {
		return ctx
	}
	var mu sync.Mutex
	var sampled time.Time
	known := map[string]bool{}
	report := func(ctx context.Context, program string) *api.CommandProgramReceipt {
		if tc.Effects.ReportProgress == nil {
			return nil
		}
		// Committed state is published even when the transition's own context ended.
		receipt, err := recorder.LiveActivitySummary(context.WithoutCancel(ctx), tc.Identity.SessionID, program)
		if err != nil || len(receipt.Activities) == 0 {
			return nil
		}
		tc.Effects.Out.MarkProgramProgressPublished()
		tc.Effects.ReportProgress(api.ToolProgress{Phase: "executing", CommandProgram: &receipt})
		return &receipt
	}
	return invocation.WithActivityObserver(ctx, invocation.ActivityObserver{
		Execution: func(ctx context.Context, program, execution string) {
			if tc.Effects.ReportProgress == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			// Repetitions coalesce; new structural states publish immediately.
			transition, err := recorder.ActivityTransition(context.WithoutCancel(ctx), execution)
			if err != nil {
				return
			}
			if known[transition] && time.Since(sampled) < time.Second {
				return
			}
			if report(ctx, program) != nil {
				known[transition] = true
				sampled = time.Now()
			}
		},
		Settled: func(ctx context.Context, program string) {
			mu.Lock()
			delivered := report(ctx, program)
			mu.Unlock()
			if diagEnabled && recorder != nil {
				observer := cmddiag.DefaultObserver() //nolint:contextcheck // The process-wide observer outlives this command.
				observeSettledProgramDiagnostics(observer, recorder, tc.Identity.SessionID, tc.Identity.ToolCallID, program, delivered)
			}
		},
	})
}

func bindProgramRunOwners(
	ctx context.Context,
	r *ProgramRuntime,
	run *programRun,
	tc tools.ToolContext,
	args map[string]any,
	paths *projectpaths.ProgramPaths,
	memory *toolcontract.ProgramMemory,
) (context.Context, ProgramOwners, *commandFailureAttempt, *programVerificationSource, error) {
	run.windows = &tools.ProgramWindows{}
	ctx = tools.WithProgramWindows(ctx, run.windows)
	ctx = tools.WithCommandReadObserver(ctx, func(ctx context.Context, root, path string) error {
		run.observeProvenanceFileRead(ctx, root, path)
		return nil
	})
	failures := r.FailureTracker
	if run.repeated {
		failures = nil
	}
	failureAttempt, verification, err := beginProgramAttempt(ctx, failures, tc, args, paths.Cwd().Abs)
	if err != nil {
		return ctx, ProgramOwners{}, nil, nil, err
	}
	run.drafts = tools.NewProgramDrafts(run.tool, verification.observeLaunch)
	ctx = tools.WithProgramDrafts(ctx, run.drafts)
	var owners ProgramOwners
	if r.Owners != nil {
		if owners, err = r.Owners(tc, paths, memory, r.sessionResources(tc.Identity.SessionID)); err != nil {
			return ctx, ProgramOwners{}, nil, nil, err
		}
	}
	run.executor, run.registry, run.recorder, run.supervisor, run.progress = r.Executor, r.Registry, r.Recorder, r.Supervisor, r.Progress
	run.sessions, run.custody = r.Sessions, r.Provenance
	run.externalHidden = r.ExternalHidden
	run.pythonRunner = r.PortablePython
	run.documents.publish = owners.PublishDocument
	return ctx, owners, failureAttempt, verification, nil
}
