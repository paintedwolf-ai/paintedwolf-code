package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// bindRecordWrites makes the workers relation writable through the services that
// the task and worker_cancel tools use.
func (b *serveBuilder) bindRecordWrites(rows *worker.WorkerRows) error {
	service, err := recordrelations.WriteService(recordrelations.Workers)
	if err != nil {
		return err
	}
	if err := b.sessions.Records.Bind(service, rows); err != nil {
		return err
	}
	b.execution.Host.Executor.Records.SetWrites(toolexecution.RecordWrites{
		Store: b.sessions.Records,
		Preparers: map[string]func(tools.ToolContext) recordcommits.Preparer{
			service: func(tc tools.ToolContext) recordcommits.Preparer {
				return worker.WorkerRowPreparer{Rows: rows, Tool: tc, Admit: func(ctx context.Context, args map[string]any, earlier []wire.WorkerTask) error {
					return b.sessions.Manager.Coordinator.Guards.BeforeWorkerRow(ctx, tc.Identity.SessionID, args, earlier)
				}}
			},
		},
	})
	return nil
}
