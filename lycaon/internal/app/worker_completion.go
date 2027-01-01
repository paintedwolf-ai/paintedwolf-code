package app

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// deliveryRowPreparer checks what a worker delivers against the shape of its
// columns and then against what the round did.
func (b *serveBuilder) deliveryRowPreparer(tc tools.ToolContext) recordcommits.Preparer {
	return workerdeliveries.RowPreparer{Submit: func(ctx context.Context, columns map[string]any) (*wire.WorkerReportAcceptance, error) {
		view := b.sessions.Manager.Catalog.ViewForSessionID(ctx, tc.Identity.SessionID)
		if err := validateRow(view, workerdeliveries.InsertSchema, recordrelations.Deliveries, columns); err != nil {
			return nil, err
		}
		report := maps.Clone(columns)
		if summary, given := report["summary"]; given {
			delete(report, "summary")
			report["brief"] = summary
		}
		return b.workerRuntime.CheckDelivery(ctx, report, tc, b.workflows.Manager.Assignments.ValidateCoverageCompletion)
	}}
}

// reportDelivered gives the call the report that its command delivered, and the
// delivery the source it was made from. The call may have returned before.
func (b *serveBuilder) reportDelivered(ctx context.Context, tc tools.ToolContext, records []recordcommits.Record) error {
	deliveries := b.storage.Sessions.Deliveries
	report, err := deliveries.Settled(ctx, records)
	if err != nil || report == nil {
		return err
	}
	if tc.Effects.Out != nil {
		tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) { out.WorkerReport = report })
	}
	revision, rootDigest := sourceledger.SettledVerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	return deliveries.Seal(ctx, report.WorkerID, revision, rootDigest)
}
