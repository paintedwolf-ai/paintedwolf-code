package app

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// recordWriter is what one relation's writes run on: the service of the tools
// that do the same, and the preparer of a tool call when a row needs one.
type recordWriter struct {
	relation recordrelations.Name
	service  recordcommits.Service
	preparer func(tools.ToolContext) recordcommits.Preparer
}

// bindRecordWrites makes the record relations writable.
func (b *serveBuilder) bindRecordWrites(workers *worker.WorkerRows) error {
	plan := &planrows.Service{Plans: b.boards.Progress, Deliver: b.events.Outbox.Notify}
	closure := b.sessions.Manager.Coordinator.ProgressClosure
	writers := []recordWriter{
		{relation: recordrelations.Workers, service: workers, preparer: b.workerRowPreparer(workers)},
		{relation: recordrelations.Plan, service: plan, preparer: planRowPreparer},
		{relation: recordrelations.ResultAcknowledgements, service: &progressclosure.AcknowledgementRows{Closure: closure}, preparer: func(tools.ToolContext) recordcommits.Preparer {
			return progressclosure.AcknowledgementPreparer{Closure: closure, Database: b.storage.Database}
		}},
		{relation: recordrelations.SharedFindings, service: &findings.RowService{Store: b.boards.Findings}, preparer: b.findingRowPreparer},
	}
	writes := toolexecution.RecordWrites{
		Store:     b.sessions.Records,
		Preparers: map[string]func(tools.ToolContext) recordcommits.Preparer{},
		Minters: map[recordrelations.Name]func(context.Context, string) (int64, error){
			recordrelations.Plan:       b.boards.Progress.MintItem,
			recordrelations.PlanChecks: b.boards.Progress.MintCheck,
		},
	}
	for _, w := range writers {
		name, err := recordrelations.WriteService(w.relation)
		if err != nil {
			return err
		}
		if err := b.sessions.Records.Bind(name, w.service); err != nil {
			return err
		}
		if w.preparer != nil {
			writes.Preparers[name] = w.preparer
		}
	}
	b.execution.Host.Executor.Records.SetWrites(writes)
	return nil
}

func planRowPreparer(tc tools.ToolContext) recordcommits.Preparer {
	return planrows.Preparer{TurnID: tc.Turn.UserIntentID, ReportTurn: progress.OnReportTurn(tc.Turn.TurnSurfaceID)}
}

func (b *serveBuilder) workerRowPreparer(rows *worker.WorkerRows) func(tools.ToolContext) recordcommits.Preparer {
	return func(tc tools.ToolContext) recordcommits.Preparer {
		return worker.WorkerRowPreparer{Rows: rows, Tool: tc, Admit: func(ctx context.Context, args map[string]any, earlier []wire.WorkerTask) error {
			return b.sessions.Manager.Coordinator.Guards.BeforeWorkerRow(ctx, tc.Identity.SessionID, args, earlier)
		}}
	}
}

func (b *serveBuilder) findingRowPreparer(tc tools.ToolContext) recordcommits.Preparer {
	return findings.RowPreparer{
		RootSession: tc.ChatSessionID(), Author: reporting.FindingAuthor(tc),
		Ground: func(ctx context.Context, n findings.Note) error {
			err := b.boards.Grounding.AuditFindingRow(ctx, n.Summary, n.Ref, tc)
			var reject *toolrejection.ToolReject
			if errors.As(err, &reject) {
				return &findings.InvalidError{Code: reject.Code, Data: reject.Data}
			}
			return err
		},
	}
}
