package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// bindRecordWrites makes the workers and path_reservations relations writable
// through the services that the tools for them use.
func (b *serveBuilder) bindRecordWrites(rows *worker.WorkerRows) error {
	reservations := call.NewReservationRows(b.boards.Calls, b.events.Agents)
	preparers := map[string]func(tools.ToolContext) recordcommits.Preparer{}
	for _, write := range []struct {
		relation recordrelations.Name
		service  recordcommits.Service
		preparer func(tools.ToolContext) recordcommits.Preparer
	}{
		{recordrelations.Workers, rows, func(tc tools.ToolContext) recordcommits.Preparer {
			return worker.WorkerRowPreparer{Rows: rows, Tool: tc, Admit: func(ctx context.Context, args map[string]any, earlier []wire.WorkerTask) error {
				return b.sessions.Manager.Coordinator.Guards.BeforeWorkerRow(ctx, tc.Identity.SessionID, args, earlier)
			}}
		}},
		{recordrelations.PathReservations, reservations, func(tc tools.ToolContext) recordcommits.Preparer {
			return call.ReservationRowPreparer{Rows: reservations, Tool: tc}
		}},
	} {
		name, err := recordrelations.WriteService(write.relation)
		if err != nil {
			return err
		}
		if err := b.sessions.Records.Bind(name, write.service); err != nil {
			return err
		}
		preparers[name] = write.preparer
	}
	b.execution.Host.Executor.SetRecordWrites(toolexecution.RecordWrites{Store: b.sessions.Records, Preparers: preparers})
	return nil
}
