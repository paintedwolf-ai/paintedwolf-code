package workflow

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type Ambient struct {
	Runs     runstate.RunsRepository
	Sessions SessionReader
	Resolver *catalog.Resolver
	Starts   *lifecycle.Admission
	Controls *lifecycle.Commands
}

// StartAmbient attaches an ambient workflow without a start-approval gate.
func (m *Ambient) StartAmbient(ctx context.Context, sessionID, workflowID, version string) (*api.WorkflowRun, error) {
	return m.Starts.Start(hostctx.WithAmbientAttach(ctx), sessionID, api.StartWorkflowRunRequest{
		WorkflowID:      workflowID,
		WorkflowVersion: version,
	})
}

// EnsureSessionWorkflow binds an active workflow before a new user request. A
// run whose stored definition is unusable can only end, so it makes way. So does
// an ambient run in a missing phase; a chosen workflow is left by its person.
// Worker sessions retain their parent's execution scope.
func (m *Ambient) EnsureSessionWorkflow(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	authority, err := m.Sessions.ResolveEffectiveMode(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if authority.Mode == api.SessionModeAsk && (run == nil || runstate.IsAmbientRun(run)) {
		return nil, nil
	}
	if run != nil {
		manifest, err := m.Resolver.ForRun(ctx, run)
		if err == nil && runstate.IsAmbientRun(run) {
			_, err = manifest.CurrentPhase(run)
		}
		var missing *workflowdef.PhaseMissingError
		if !runstate.StoredDefinitionUnusable(err) && !errors.As(err, &missing) {
			return run, nil
		}
		if err := m.Controls.EndUnusable(ctx, run.ID); err != nil {
			return nil, err
		}
		return m.EnsureSessionWorkflow(ctx, sessionID)
	}
	sess, err := m.Sessions.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, runstate.ErrNoActiveRun
	}
	if sess.IsWorkerChild() {
		return nil, nil
	}
	ref, err := workflowdef.LoadRegistryConfig(extpacks.Bundled(config.PlatformFlows))
	if err != nil {
		return nil, err
	}
	run, err = m.StartAmbient(ctx, sessionID, ref.ID, ref.Version)
	if errors.Is(err, runstate.ErrActiveRunExists) {
		// Keep a concurrently started workflow.
		return m.Runs.ActiveBySession(ctx, sessionID)
	}
	return run, err
}

// ParallelTaskLimits returns the worker limits the active phase declares.
func (m *Ambient) ParallelTaskLimits(ctx context.Context, sessionID string) (workflowfacts.ParallelTaskLimits, error) {
	phase, err := m.activePhaseDef(ctx, sessionID)
	if err != nil || phase.ParallelTask == nil {
		return workflowfacts.ParallelTaskLimits{}, err
	}
	return workflowfacts.ParallelTaskLimits{
		Total: phase.ParallelTask.MaxWorkers,
		Read:  phase.ParallelTask.MaxReadWorkers,
		Write: phase.ParallelTask.MaxWriteWorkers,
	}, nil
}

// PhaseTouchPaths returns touch.paths for the active delegate phase.
func (m *Ambient) PhaseTouchPaths(ctx context.Context, sessionID string) ([]string, error) {
	phase, err := m.activePhaseDef(ctx, sessionID)
	return append([]string(nil), phase.TouchPaths...), err
}

// activePhaseDef returns the zero phase when no run is active.
func (m *Ambient) activePhaseDef(ctx context.Context, sessionID string) (workflowdef.PhaseDef, error) {
	if m == nil || sessionID == "" {
		return workflowdef.PhaseDef{}, nil
	}
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return workflowdef.PhaseDef{}, runstate.Unread("active workflow run", err)
	}
	if active == nil {
		return workflowdef.PhaseDef{}, nil
	}
	manifest, err := m.Resolver.ForRun(ctx, active)
	if err != nil {
		return workflowdef.PhaseDef{}, runstate.Unread("workflow of run", err)
	}
	return manifest.CurrentPhase(active)
}
