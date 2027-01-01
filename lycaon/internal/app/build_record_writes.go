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
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workflow/draftrows"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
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
	runs := b.workflows.Manager
	compositions := &draftrows.Compositions{Composer: b.workflows.Composer, Drafts: b.workflows.Drafts}
	saves := &draftrows.Saves{Persister: b.workflows.Persister, Drafts: b.workflows.Drafts}
	proposals := &draftrows.Proposals{Resolver: &runs.Resolver, Scaffold: runs.Blueprints.Scaffold}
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
		{relation: recordrelations.FanoutLegs, service: &runrows.Service{Fanout: runs.Fanout, Phases: runs.Phases, Verdicts: runs.Verdicts}, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return runrows.Preparer{Runs: runs.Store.Runs, Ask: tc.Source.AskMode}
		}},
		{relation: recordrelations.WorkflowCompositions, service: compositions, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return compositions.Preparer(tc.ActiveRootPath())
		}},
		{relation: recordrelations.WorkflowSaves, service: saves, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return saves.Preparer(tc.ActiveRootPath())
		}},
		{relation: recordrelations.WorkflowProposals, service: proposals, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return proposals.Preparer(tc.ActiveRootPath())
		}},
		{relation: recordrelations.BlueprintPlans, service: &workerplan.Blueprints{Plan: b.workerRuntime.Plan}, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return workerplan.BlueprintPreparer{Plan: b.workerRuntime.Plan, ProjectID: tc.Identity.ProjectID, WorkspacePath: tc.ActiveRootPath()}
		}},
		{relation: recordrelations.SharedFindings, service: &findings.RowService{Store: b.boards.Findings}, preparer: b.findingRowPreparer},
	}
	writes := toolexecution.RecordWrites{
		Store:     b.sessions.Records,
		Profiles:  b.execution.Host.Boundary,
		Current:   b.sessions.Manager.ToolContext.Current,
		Rules:     b.sessions.Manager.Coordinator.Guards.BeforeRow,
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
