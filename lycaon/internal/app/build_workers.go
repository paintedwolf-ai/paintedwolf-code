package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/progress"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireWorkers() error {
	err := b.workerRuntime.BuildWorkers(b.startup.ctx, workerruntime.Dependencies{
		Git:       b.git.mgr,
		Workflows: b.workflows,
		Sessions:  b.sessions,
		Storage:   b.storage,
		Execution: b.execution,
		Scanning:  b.scanning,
		Catalog:   b.catalog,
		Agents:    b.agents,
		Providers: b.providers,
		Coordinator: func() *coordinator.Runtime {
			return b.server.Coordinator
		},
		StartOrchestratedTopology: func(ctx context.Context, sessionID string, run *wire.WorkflowRun) {
			if b.server.Server != nil {
				b.server.Server.Admin.Workflow.Topology.StartOrchestratedTopologyForRun(ctx, sessionID, run)
			}
		},
		Progress: func() progress.Store {
			if b.boards != nil {
				return b.boards.Progress
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	b.startup.resources.Track("worker-branch-root", 160, func(context.Context) error { b.workerRuntime.Workspace.GiveUpBranchRoot(); return nil })
	return nil
}
