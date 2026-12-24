package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// bindRecordWrites makes record relations writable through the services that
// the released tools use: workers for task and worker_cancel, deliveries for
// complete_leg.
func (b *serveBuilder) bindRecordWrites(rows *worker.WorkerRows) error {
	deliveries := b.storage.Sessions.Deliveries
	writes := toolexecution.RecordWrites{
		Store: b.sessions.Records, Preparers: map[string]func(tools.ToolContext) recordcommits.Preparer{},
		Settled: func(ctx context.Context, tc tools.ToolContext, records []recordcommits.Record) error {
			report, err := deliveries.Settled(ctx, records)
			if err != nil || report == nil {
				return err
			}
			if tc.Effects.Out != nil {
				tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) { out.WorkerReport = report })
			}
			// The call may have returned before its command ended.
			revision, rootDigest := sourceledger.SettledVerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
			return deliveries.Seal(ctx, report.WorkerID, revision, rootDigest)
		},
	}
	check := checkCompleteLeg(b)
	for _, bound := range []struct {
		relation recordrelations.Name
		service  recordcommits.Service
		preparer func(tools.ToolContext) recordcommits.Preparer
	}{
		{recordrelations.Workers, rows, func(tc tools.ToolContext) recordcommits.Preparer {
			return worker.WorkerRowPreparer{Rows: rows, Tool: tc, Admit: func(ctx context.Context, args map[string]any, earlier []wire.WorkerTask) error {
				return b.sessions.Manager.Coordinator.Guards.BeforeWorkerRow(ctx, tc.Identity.SessionID, args, earlier)
			}}
		}},
		{recordrelations.Deliveries, workerdeliveries.NewRows(deliveries), func(tc tools.ToolContext) recordcommits.Preparer {
			return workerdeliveries.RowPreparer{Submit: func(ctx context.Context, args map[string]any) (*wire.WorkerReportAcceptance, error) {
				return check(ctx, args, tc)
			}}
		}},
	} {
		name, err := recordrelations.WriteService(bound.relation)
		if err != nil {
			return err
		}
		if err := b.sessions.Records.Bind(name, bound.service); err != nil {
			return err
		}
		writes.Preparers[name] = bound.preparer
	}
	b.execution.Host.Executor.Records.SetWrites(writes)
	return nil
}
