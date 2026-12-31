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
		StartOrchestratedTopology: func(ctx context.Context, sessionID string, run *wire.WorkflowRun) error {
			if b.server.Server != nil {
				return b.server.Server.Admin.Workflow.Topology.StartOrchestratedTopologyForRun(ctx, sessionID, run)
			}
			return nil
		},
		Progress: func() progress.Store {
			if b.boards != nil {
				return b.boards.Progress
			}
			return nil
		},
		TrackResource: b.startup.resources.Track,
		Retry:         b.deliverOrRetry,
	})
	if manager := b.workerRuntime.Workspace; manager != nil {
		b.startup.resources.Track("worker-folder-recovery", 79, func(context.Context) error {
			manager.CloseRecovery()
			return nil
		})
	}
	return err
}
