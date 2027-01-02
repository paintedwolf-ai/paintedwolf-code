package app

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanrequests "github.com/lycaon/lycaon/internal/scan/requests"
	"github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workflow/draftrows"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
)

// recordWriter is what one relation's writes run on: their service, and the
// preparer of a call when a row needs one.
type recordWriter struct {
	relation recordrelations.Name
	service  recordcommits.Service
	preparer func(tools.ToolContext) recordcommits.Preparer
}

// bindRecordWrites makes the record relations writable.
func (b *serveBuilder) bindRecordWrites(decided *worker.ResultDecisionRows) error {
	workers := b.workerRuntime.Rows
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
		{relation: recordrelations.Plan, service: plan, preparer: b.planRowPreparer},
		{relation: recordrelations.ResultAcknowledgements, service: &progressclosure.AcknowledgementRows{Closure: closure}, preparer: func(tools.ToolContext) recordcommits.Preparer {
			return progressclosure.AcknowledgementPreparer{Closure: closure, Database: b.storage.Database}
		}},
		{relation: recordrelations.Notes, service: &worker.NoteRows{Records: b.boards.WorkerRecords, NeedsReply: b.sessions.Manager.Coordinator.Workers.MessageNeedsReply}},
		{relation: recordrelations.Deliveries, service: workerdeliveries.NewRows(b.storage.Sessions.Deliveries), preparer: b.deliveryRowPreparer},
		{relation: recordrelations.Landings, service: decided, preparer: func(tools.ToolContext) recordcommits.Preparer { return decided }},
		{relation: recordrelations.DecisionRequests, service: requests, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return decisions.RequestPreparer{Artifacts: b.boards.Visual, Tool: tc}
		}},
		{relation: recordrelations.DecisionAnswers, service: answers, preparer: func(tools.ToolContext) recordcommits.Preparer { return answers }},
		{relation: recordrelations.UserQuestions, service: &workflowinputs.QuestionRows{Asks: asks, Deliver: b.events.Outbox.Notify}, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return workflowinputs.QuestionPreparer{Asks: asks, Boundary: b.execution.Host.Boundary, Tool: tc}
		}},
		{relation: recordrelations.ScanRequests, service: b.scanning.Requests, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
			return scanrequests.Preparer{Rows: b.scanning.Requests, Tool: tc, Scope: b.scanning.ScopeOf}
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
	watchProposals := &watch.ProposalRows{Store: b.watchStore()}
	writers = append(writers, recordWriter{relation: recordrelations.StandingWatches, service: watchProposals, preparer: func(tc tools.ToolContext) recordcommits.Preparer {
		return watch.ProposalPreparer{Rows: watchProposals, Tool: tc, ProjectChat: b.projectChat}
	}})
	writes := toolexecution.RecordWrites{
		Store:    b.sessions.Records,
		Profiles: b.execution.Host.Boundary,
		Current:  b.sessions.Manager.ToolContext.Current,
		Settled: func(ctx context.Context, tc tools.ToolContext, records []recordcommits.Record) error {
			return errors.Join(b.reportDelivered(ctx, tc, records), decided.Settled(ctx, tc, records))
		},
		Shape:     b.checkRowShape,
		Rules:     b.sessions.Manager.Coordinator.Guards.BeforeRow,
		Preparers: map[string]func(tools.ToolContext) recordcommits.Preparer{},
		Minters: map[recordrelations.Name]func(context.Context, string) (int64, error){
			recordrelations.Plan:       b.boards.Progress.MintItem,
			recordrelations.PlanChecks: b.boards.Progress.MintCheck,
		},
		Existing: map[recordrelations.Name]func(context.Context, string) (string, error){
			recordrelations.Plan: func(ctx context.Context, sessionID string) (string, error) {
				snapshot, err := b.boards.Progress.Snapshot(ctx, sessionID)
				if err != nil {
					return "", err
				}
				return planrows.NameItems(snapshot.Rows, true)
			},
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

// checkRowShape refuses a new row with everything in it that its columns do not
// take, and the form of each column concerned.
func (b *serveBuilder) checkRowShape(ctx context.Context, sessionID string, r recordrelations.WriteRequest) error {
	found, err := b.sessions.Manager.Catalog.ViewForSessionID(ctx, sessionID).CheckRow(r)
	if err != nil || len(found.Faults) == 0 {
		return err
	}
	facts, err := found.Facts(ctx)
	if err != nil {
		return err
	}
	return r.Refuse(policycode.ToolArgsInvalid, facts)
}

func (b *serveBuilder) planRowPreparer(tc tools.ToolContext) recordcommits.Preparer {
	return planrows.Preparer{
		TurnID: tc.Turn.UserIntentID, ReportTurn: progress.OnReportTurn(tc.Turn.TurnSurfaceID),
		Content: checkContent(b.execution.Host.Boundary, tc),
	}
}

func (b *serveBuilder) findingRowPreparer(tc tools.ToolContext) recordcommits.Preparer {
	return findings.RowPreparer{
		RootSession: tc.ChatSessionID(), Author: findingAuthor(tc),
		Ground: func(ctx context.Context, n findings.Note, again bool) error {
			err := b.boards.Grounding.AuditFinding(ctx, n.Summary, n.Ref, again, tc)
			var reject *toolrejection.ToolReject
			if errors.As(err, &reject) {
				return &findings.InvalidError{Code: reject.Code, Data: reject.Data}
			}
			return err
		},
	}
}

// findingAuthor names who records a finding: a worker's job, or the agent.
func findingAuthor(tc tools.ToolContext) string {
	if job := strings.TrimSpace(tc.Identity.WorkerJobID); job != "" {
		return job
	}
	return strings.TrimSpace(tc.Identity.Agent)
}
