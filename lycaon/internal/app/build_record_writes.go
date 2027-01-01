package app

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/catalogview"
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
	reservations := call.NewReservationRows(b.boards.Calls, b.events.Agents)
	writers := []recordWriter{
		{relation: recordrelations.Workers, service: workers, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return worker.WorkerRowPreparer{Rows: workers, Tool: tc}
		}},
		{relation: recordrelations.PathReservations, service: reservations, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return call.ReservationRowPreparer{Rows: reservations, Tool: tc}
		}},
		{relation: recordrelations.Plan, service: plan, preparer: planRowPreparer},
		{relation: recordrelations.ResultAcknowledgements, service: &progressclosure.AcknowledgementRows{Closure: closure}, preparer: func(tools.ToolContext) recordcommits.Preparer {
			return progressclosure.AcknowledgementPreparer{Closure: closure, Database: b.storage.Database}
		}},
		{relation: recordrelations.Notes, service: &worker.NoteRows{Records: b.boards.WorkerRecords, NeedsReply: b.sessions.Manager.Coordinator.Workers.MessageNeedsReply}},
		{relation: recordrelations.SharedFindings, service: &findings.RowService{Store: b.boards.Findings}, preparer: b.findingRowPreparer},
	}
	writes := toolexecution.RecordWrites{
		Store:     b.sessions.Records,
		Profiles:  b.execution.Host.Boundary,
		Current:   b.sessions.Manager.ToolContext.Current,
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
	b.execution.Host.Executor.Metadata.SetRecordServices(b.sessions.Records.Serves)
	b.execution.Host.Executor.Records.SetWrites(writes)
	return nil
}

// validateWorkerStart checks a start against the limits of its row before the
// policy reads it.
func validateWorkerStart(view *catalogview.View, args map[string]any) error {
	if view == nil {
		return errors.New("session tool catalog unavailable")
	}
	if view.Unavailable != nil {
		return view.Unavailable
	}
	meta, ok := view.ToolSchemas.ToolMeta("workers_insert")
	if !ok || !tools.SchemaRequiresValidation(meta.ArgsSchema) {
		return errors.New("schema of a worker start unavailable")
	}
	if reject := tools.ValidateCallArguments(string(recordrelations.Workers), args, meta.ArgsSchema, tools.ToolContext{}); reject != nil {
		return reject
	}
	return nil
}

func planRowPreparer(tc tools.ToolContext) recordcommits.Preparer {
	return planrows.Preparer{TurnID: tc.Turn.UserIntentID, ReportTurn: progress.OnReportTurn(tc.Turn.TurnSurfaceID)}
}

func (b *serveBuilder) findingRowPreparer(tc tools.ToolContext) recordcommits.Preparer {
	return findings.RowPreparer{
		RootSession: tc.ChatSessionID(), Author: reporting.FindingAuthor(tc),
		Ground: func(ctx context.Context, n findings.Note, again bool) error {
			err := b.boards.Grounding.AuditFindingRow(ctx, n.Summary, n.Ref, again, tc)
			var reject *toolrejection.ToolReject
			if errors.As(err, &reject) {
				return &findings.InvalidError{Code: reject.Code, Data: reject.Data}
			}
			return err
		},
	}
}
