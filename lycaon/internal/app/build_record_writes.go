package app

import (
	"context"
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/worker"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
)

// recordWriter is what one relation's writes run on: the service of the tools
// that do the same, and the preparer of a tool call when a row needs one.
type recordWriter struct {
	relation recordrelations.Name
	service  recordcommits.Service
	preparer func(tools.ToolContext) recordcommits.Preparer
}

// bindRecordWrites makes the record relations writable.
func (b *serveBuilder) bindRecordWrites(workers *worker.WorkerRows, decided *worker.ResultDecisionRows) error {
	plan := &planrows.Service{Plans: b.boards.Progress, Deliver: b.events.Outbox.Notify}
	closure := b.sessions.Manager.Coordinator.ProgressClosure
	reservations := call.NewReservationRows(b.boards.Calls, b.events.Agents)
	asks, answers := b.workflows.Manager.Asks, b.boards.DecisionAnswers
	answers.UserAnswered = b.userAnswered
	store, ok := b.sessions.Decisions.(*decisions.SQL)
	if !ok {
		return errors.New("worker questions need the durable decision store")
	}
	requests := &decisions.RequestRows{Store: store}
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
		{relation: recordrelations.Deliveries, service: workerdeliveries.NewRows(b.storage.Sessions.Deliveries), preparer: b.deliveryRowPreparer},
		{relation: recordrelations.Landings, service: decided, preparer: func(tools.ToolContext) recordcommits.Preparer { return decided }},
		{relation: recordrelations.DecisionRequests, service: requests, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return decisions.RequestPreparer{Artifacts: b.boards.Visual, Tool: tc}
		}},
		{relation: recordrelations.DecisionAnswers, service: answers, preparer: func(tools.ToolContext) recordcommits.Preparer { return answers }},
		{relation: recordrelations.UserQuestions, service: &workflowinputs.QuestionRows{Asks: asks, Deliver: b.events.Outbox.Notify}, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return workflowinputs.QuestionPreparer{Asks: asks, Boundary: b.execution.Host.Boundary, Tool: tc}
		}},
		{relation: recordrelations.SharedFindings, service: &findings.RowService{Store: b.boards.Findings}, preparer: b.findingRowPreparer},
	}
	writes := toolexecution.RecordWrites{
		Store:    b.sessions.Records,
		Profiles: b.execution.Host.Boundary,
		Current:  b.sessions.Manager.ToolContext.Current,
		Settled: func(ctx context.Context, tc tools.ToolContext, records []recordcommits.Record) error {
			return errors.Join(b.reportDelivered(ctx, tc, records), decided.Settled(ctx, tc, records))
		},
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

// validateWorkerRowTask uses the session's task schema before policy reads
// the arguments. The row alone may also set the worker's results bound.
func validateWorkerRowTask(view *catalogview.View, args map[string]any) error {
	if view == nil {
		return errors.New("session tool catalog unavailable")
	}
	if view.Unavailable != nil {
		return view.Unavailable
	}
	meta, ok := view.ToolSchemas.ToolMeta(toolcontract.ToolTask)
	if !ok || !tools.SchemaRequiresValidation(meta.ArgsSchema) {
		return errors.New("session task schema unavailable")
	}
	if _, set := args["results_ahead"]; set {
		args = maps.Clone(args)
		delete(args, "results_ahead")
	}
	if reject := tools.ValidateCallArguments(toolcontract.ToolTask, args, meta.ArgsSchema, tools.ToolContext{}); reject != nil {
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
