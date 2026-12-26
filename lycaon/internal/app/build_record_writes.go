package app

import (
	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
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
			return worker.WorkerRowPreparer{Rows: rows, Tool: tc}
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
	b.execution.Host.Executor.Records.SetWrites(toolexecution.RecordWrites{
		Store:     b.sessions.Records,
		Profiles:  b.execution.Host.Boundary,
		Current:   b.sessions.Manager.ToolContext.Current,
		Preparers: preparers,
	})
	return nil
}
