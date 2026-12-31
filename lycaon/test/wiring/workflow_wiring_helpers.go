package wiring

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func waitTopologyStageComplete(t *testing.T, mgr *workflow.RunManager, runID, stage string) {
	t.Helper()
	testutil.WaitFor(t, "the topology stage completes", func() bool {
		vars, err := mgr.Store.Runs.GetScaffoldVars(context.Background(), runID)
		if err != nil {
			return false
		}
		stages, _ := vars["topology_stages"].(map[string]any)
		entry, _ := stages[stage].(map[string]any)
		return entry != nil && entry["complete"] == true
	})
}

func WaitWorkflowPhase(t *testing.T, ctx context.Context, mgr *workflow.RunManager, runID, phase string) {
	t.Helper()
	got := ""
	testutil.WaitFor(t, "the workflow reaches the phase", func() bool {
		run, err := mgr.Store.Runs.Get(ctx, runID)
		if err != nil || run == nil {
			return false
		}
		got = run.CurrentPhase
		return got == phase
	})
}

// activeWorkflowVersion returns the newest version the harness catalog lets a
// new run start; sealed archive versions are retired.
func activeWorkflowVersion(t *testing.T, h *Harness, workflowID string) string {
	t.Helper()
	for _, manifest := range h.Workflows.Manager.Resolver.Overlay.List() {
		if manifest.ID == workflowID && !manifest.Retired {
			return manifest.Version
		}
	}
	t.Fatalf("workflow %s has no startable version", workflowID)
	return ""
}

func startTopologyWorkflowRun(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, workflowID string) *api.WorkflowRun {
	t.Helper()
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: workflowID, WorkflowVersion: activeWorkflowVersion(t, h, workflowID),
	})
	testutil.FailErr(t, "StartHuman "+workflowID, err)
	return run
}

func fanOutWorkersForRun(t *testing.T, h *Harness, runID string) []api.WorkerTask {
	t.Helper()
	if h == nil || h.Workers.Records == nil || h.Workers.Queue == nil {
		t.Fatal("worker records and queue required")
	}
	records, err := h.Workers.Records.ByWorkflowRun(context.Background(), runID)
	testutil.FailErr(t, "ByWorkflowRun", err)
	if len(records) == 0 {
		t.Fatal("expected topology workers for workflow run")
	}
	tasks, err := h.Workers.Tasks.ListByWorkflowRunID(context.Background(), runID)
	testutil.FailErr(t, "ListByWorkflowRunID", err)
	out := make([]api.WorkerTask, 0, len(tasks))
	for _, task := range tasks {
		if task.WorkflowWorkID != "" {
			out = append(out, task)
		}
	}
	return out
}

func assertFanOutWorkers(t *testing.T, tasks []api.WorkerTask, wantProfile string, wantCount int) {
	t.Helper()
	if len(tasks) != wantCount {
		t.Fatalf("fan_out workers = %d want %d", len(tasks), wantCount)
	}
	for _, task := range tasks {
		if task.AgentType != wantProfile {
			t.Fatalf("worker %q agent = %q want %q", task.ID, task.AgentType, wantProfile)
		}
		if task.Status != api.WorkerStatusComplete {
			t.Fatalf("worker %q status = %q want complete", task.ID, task.Status)
		}
	}
}

// Expected worker profiles and counts come from the run's topology.
func assertFanOutWorkersMatchTopology(t *testing.T, h *Harness, runID string, tasks []api.WorkerTask) {
	t.Helper()
	m, err := h.Workflows.Manager.Resolver.ForRunID(context.Background(), runID)
	testutil.FailErr(t, "manifest for run "+runID, err)
	workflowID := m.ID
	spec, err := orchestration.LoadTopologyFromFile(extpacks.Bundled(config.PlatformFlows.Join("_topologies", m.Topology+".yaml")))
	testutil.FailErr(t, "load topology "+m.Topology, err)
	if spec.FanOut == nil {
		t.Fatalf("workflow %q topology %q is not fan_out", workflowID, m.Topology)
	}
	wantCount := len(spec.FanOut.Subtasks)
	if spec.FanOut.MaxWorkers > 0 && spec.FanOut.MaxWorkers < wantCount {
		wantCount = spec.FanOut.MaxWorkers
	}
	assertFanOutWorkers(t, tasks, spec.FanOut.ProfileID, wantCount)
}

func deliverTopologyReport(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, runID string) {
	t.Helper()
	if _, ok := h.Sessions.Manager.Runner.Coordinator.Kicks().PeekPendingKickID(sess.ID); ok {
		h.Sessions.Manager.Runner.Coordinator.Kicks().ClearPending(sess.ID)
	}
	run, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "load report phase", err)
	manifest, err := h.Workflows.Manager.Resolver.ForRunID(ctx, runID)
	testutil.FailErr(t, "load report manifest", err)
	scope := api.CompletionReportScopePhase
	if manifest.ReportEnabled() {
		scope = api.CompletionReportScopeRun
	}
	messageID := uuid.NewString()
	testutil.FailErr(t, "persist grounded completion", h.Workflows.Manager.Transcript.TranscriptStore.AppendMessages(ctx, sess.ID, api.Message{
		ID: messageID, Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport,
		Content: "Completed assessment.", CreatedAt: time.Now().UTC(), WorkflowRunID: runID,
		Visibility: api.MessageVisibilityTranscript, Grounding: &api.CitationGrounding{Traced: true},
		CompletionReport: &api.CompletionReportMeta{Scope: scope, Phase: run.CurrentPhase},
	}))
	testutil.FailErr(t, "MaybeDeliverTopologyReport", h.Workflows.Manager.Reports.MaybeDeliverTopologyReport(ctx, sess.ID, messageID))
	run, err = h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "Get run after report", err)
	if run.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("status = %q want complete (phase=%q)", run.Status, run.CurrentPhase)
	}
}

func scaffoldTopologyOutput(t *testing.T, mgr *workflow.RunManager, runID, stage string) string {
	t.Helper()
	vars, err := mgr.Store.Runs.GetScaffoldVars(context.Background(), runID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	text := runstate.TopologyStageOutput(vars, stage)
	if text == "" {
		t.Fatalf("topology_stages.%s.output missing", stage)
	}
	return text
}

func startWorkflowRunAt(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, workflowID, wantPhase string) *api.WorkflowRun {
	t.Helper()
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: workflowID, WorkflowVersion: activeWorkflowVersion(t, h, workflowID),
	})
	testutil.FailErr(t, "StartHuman "+workflowID, err)
	if run.CurrentPhase != wantPhase {
		t.Fatalf("phase = %q want %s", run.CurrentPhase, wantPhase)
	}
	return run
}

func coordinatorToolContext(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, dir string) tools.ToolContext {
	t.Helper()
	call := WiringToolContext(sess.ID, dir)
	call.Identity.ProjectID = sess.ProjectID
	call.Identity.Agent = "coordinator"
	testutil.FailErr(t, "resolve source root", h.DB.QueryRowContext(ctx, "SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1", sess.ProjectID).Scan(&call.Source.ActiveRootID))
	call.Source.Roots[0].ID = call.Source.ActiveRootID
	return call
}

func invokeCoordinatorTool(t *testing.T, h *Harness, ctx context.Context, call tools.ToolContext, name string, args map[string]any) string {
	t.Helper()
	call.Identity.ToolCallID = uuid.NewString()
	out, err := h.ToolRegistry.Run(ctx, name, args, call)
	if reject := toolrejection.AsToolReject(err); reject != nil {
		t.Fatalf("invoke %s: %s %+v", name, reject.Code, reject.Data)
	}
	testutil.FailErr(t, "invoke "+name, err)
	return out
}

func satisfyFanoutPlannedAndAdvance(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, runID, dir string, legs []runstate.FanoutPlanLeg, threatModel, wantPhase string) {
	t.Helper()
	rawLegs := make([]any, 0, len(legs))
	for _, leg := range legs {
		entry := map[string]any{
			"agent_type": leg.AgentType,
			"subject":    leg.Subject,
			"prompt":     leg.Prompt,
		}
		if len(leg.DoneWhen) > 0 {
			doneWhen := make([]any, len(leg.DoneWhen))
			for i, item := range leg.DoneWhen {
				doneWhen[i] = item
			}
			entry["done_when"] = doneWhen
		}
		rawLegs = append(rawLegs, entry)
	}
	args := map[string]any{"legs": rawLegs}
	if threatModel != "" {
		args["threat_model"] = threatModel
	}
	call := coordinatorToolContext(t, h, ctx, sess, dir)
	out := invokeCoordinatorTool(t, h, ctx, call, "fanout_plan", args)
	var planned workflow.FanoutPlanToolResult
	testutil.FailErr(t, "decode fanout_plan result", json.Unmarshal([]byte(out), &planned))
	if !planned.OK || planned.Legs != len(legs) {
		t.Fatalf("fanout_plan result = %+v, want ok=true legs=%d", planned, len(legs))
	}
	run, err := h.Workflows.Manager.Phases.Advance(ctx, runID)
	testutil.FailErr(t, "Advance plan", err)
	if run.CurrentPhase != wantPhase {
		t.Fatalf("phase = %q want %s", run.CurrentPhase, wantPhase)
	}
}

func SettleScanObligationAndAdvance(t *testing.T, h *Harness, ctx context.Context, runID, wantPhase string) {
	t.Helper()
	run, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "get run", err)
	if run.CurrentPhase == wantPhase {
		return
	}
	if run.CurrentPhase != "ingest" {
		t.Fatalf("phase = %q want ingest", run.CurrentPhase)
	}
	store := scan.NewSQLStore(h.DB)
	scans, err := store.Reads.ListByWorkflowRunID(ctx, run.ID)
	testutil.FailErr(t, "ListByWorkflowRunID", err)
	if len(scans) == 0 {
		t.Fatal("scan obligation did not enqueue work")
	}
	for i := range scans {
		switch scans[i].Status {
		case api.CodeScanStatusComplete, api.CodeScanStatusFailed, api.CodeScanStatusTimedOut,
			api.CodeScanStatusCanceled, api.CodeScanStatusSuperseded:
			continue
		case api.CodeScanStatusPending:
			if _, err := store.Runs.FinalizePendingFailure(ctx, scans[i].ID, "SCAN_WIRING_SETTLE", "wiring obligation settle"); err != nil {
				testutil.FailErr(t, "FinalizePendingFailure "+scans[i].ID, err)
			}
			continue
		case api.CodeScanStatusRunning:
		}
		if _, err := store.Runs.FinalizeFailure(ctx, &scans[i], api.CodeScanStatusFailed, "SCAN_WIRING_SETTLE", "wiring obligation settle"); err != nil {
			testutil.FailErr(t, "FinalizeFailure "+scans[i].ID, err)
		}
	}
	testutil.FailErr(t, "RecordObligationTerminal", h.Workflows.Manager.Obligations.RecordObligationTerminal(ctx, runID, scan.WorkflowObligationKind))
	run, err = h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "get run after obligation", err)
	if run.CurrentPhase != wantPhase {
		t.Fatalf("phase = %q want %s", run.CurrentPhase, wantPhase)
	}
}

// appendSucceededReviewAgent records a reviewer leg and its child-session evidence.
func appendSucceededReviewAgent(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, agent, workID string) string {
	t.Helper()
	task := api.WorkerTask{
		ID: uuid.NewString(), ParentSessionID: sess.ID, AgentType: agent, Prompt: "review " + agent, Brief: "review " + agent,
		Status: api.WorkerStatusPending, SpawnReason: api.SpawnReasonHumanRequest, Scope: &api.TaskScope{Mode: "read"},
	}
	review, err := h.Workflows.Manager.Fanout.BindWorkflowTask(ctx, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}}, workID, &task)
	testutil.FailErr(t, "bind reviewer "+agent, err)
	testutil.FailErr(t, "enqueue defaults "+agent, worker.ApplyEnqueueDefaults(&task,
		project.ProjectScope{ProjectID: sess.ProjectID, WorkspacePath: sess.WorkspacePath}, worker.DefaultWorkersConfig()))
	enqueued, err := h.Workers.Queue.EnqueueWithTx(ctx, sess.ProjectID, task, func(ctx context.Context, prepared api.WorkerTask, hooks worker.TxJobHooks) (string, error) {
		err := db.InTx(ctx, h.DB, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
			if review != nil {
				if err := h.Workflows.Manager.Fanout.RecordReviewTx(ctx, tx, *review); err != nil {
					return err
				}
			}
			if err := hooks.Insert(ctx, tx); err != nil {
				return err
			}
			return hooks.Announce(ctx, tx)
		})
		return prepared.ID, err
	})
	testutil.FailErr(t, "enqueue "+agent, err)
	jobID := enqueued.ID
	child, err := h.Store.Sessions.CreateChild(ctx, sess, api.SpawnChildRequest{AgentType: agent, Prompt: "review " + agent})
	testutil.FailErr(t, "CreateChild "+agent, err)
	testutil.FailErr(t, "link "+agent, h.Workers.Queue.SetChildSessionID(ctx, jobID, child.ID))
	actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	reviewer, err := h.Workers.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "review-worker:" + jobID}, workerrecords.WorkerSpec{
		AgentType: agent, ScopeMode: workerrecords.ScopeRead, ChildSessionID: child.ID,
		Charter:       api.WorkerTaskCharter{Goal: task.Brief},
		WorkflowRunID: task.WorkflowRunID, WorkflowPhase: task.WorkflowPhase, WorkflowWorkID: task.WorkflowWorkID,
	})
	testutil.FailErr(t, "record reviewer "+agent, err)
	_, err = h.Workers.Records.AdmitRound(ctx, actor, workerrecords.Op{ID: "review-round:" + jobID}, reviewer.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: string(api.ExecutionTargetLocal),
	})
	testutil.FailErr(t, "admit review round "+agent, err)
	completeQueuedFixtureWork(t, h, ctx, sess.ProjectID, jobID)
	testutil.FailErr(t, "AppendMessages "+agent, h.Store.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		Role: api.MessageRoleTool,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID:       jobID,
			ChildSessionID: child.ID,
			AgentType:      agent,
			Status:         api.WorkerSummaryStatusComplete,
		},
	}))
	testutil.FailErr(t, "UpsertEvidenceRecord "+agent, h.Store.Evidence.UpsertEvidenceRecord(ctx, child.ID, evidence.Record{
		Handle: "read#1",
		Kind:   "read", Shape: evidence.ShapeFileRegion, SourceTool: "read", Fidelity: evidence.FidelityStructured,
		Path: "review.txt", LineRanges: []evidence.LineRange{{Start: 1, End: 1}},
		Body: []string{reviewerEvidenceLine(agent)},
	}))
	return child.ID
}

func reviewerEvidenceLine(agent string) string {
	return "reviewer evidence from " + agent
}

// reviewerCitation cites the appended reviewer's observed line by its leg handle.
func reviewerCitation(childID, agent string) api.CitationGroundingCitedEvidence {
	return api.CitationGroundingCitedEvidence{
		Handle:  childID + ":read#1",
		Excerpt: reviewerEvidenceLine(agent),
	}
}

func satisfyWorkerCycleAndAdvance(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, runID, dir string, legs []runstate.FanoutPlanLeg, holdPhase, nextPhase string) {
	t.Helper()
	call := coordinatorToolContext(t, h, ctx, sess, dir)
	for i, leg := range legs {
		invokeCoordinatorTool(t, h, ctx, call, "task", map[string]any{
			"workflow_work_id": fmt.Sprintf("leg-%d", i+1),
			"prompt":           leg.Prompt,
		})
	}
	tasks, err := h.Workers.Tasks.ListByWorkflowRunID(ctx, runID)
	testutil.FailErr(t, "ListByWorkflowRunID", err)
	if len(tasks) != len(legs) {
		t.Fatalf("spawned workflow workers = %d, want %d", len(tasks), len(legs))
	}
	bridge := &worker.SessionOutcomeBridge{
		Workers: h.Sessions.Manager.Coordinator.Workers,
		Loop:    h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges,
		Results: h.Sessions.Manager.Workers.Results,
		State:   h.Sessions.Manager.Workers.State,
		Closure: h.Sessions.Manager.Coordinator.ProgressClosure,
	}
	for i := range legs {
		claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID:       sess.ProjectID,
			ClaimedBy:       "wiring-test",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim fanout worker", err)
		if claimed == nil {
			t.Fatalf("fanout worker %d/%d is not claimable", i+1, len(legs))
		}
		// A running worker works in its child session, which its result names.
		child, err := h.Store.Sessions.CreateChild(ctx, sess, api.SpawnChildRequest{AgentType: claimed.AgentType, Prompt: claimed.Prompt})
		testutil.FailErr(t, "create fanout worker session", err)
		testutil.FailErr(t, "link fanout worker session", h.Workers.Queue.SetChildSessionID(ctx, claimed.ID, child.ID))
		claimed.ChildSessionID = child.ID
		report := &api.WorkerCompletionReport{LegStatus: "complete"}
		if claimed.WorkflowRunID != "" {
			assignment, err := h.Workflows.Manager.Assignments.TaskCoverageAssignment(ctx, claimed)
			testutil.FailErr(t, "load fanout coverage assignment", err)
			if assignment != nil && assignment.CoverageRequired {
				report.CoverageReview = coverageReviewFixture(assignment.Subject.Facts)
			}
		}
		result := api.WorkerResult{
			Status:           "complete",
			Summary:          claimed.Brief + " done",
			ReportEvaluated:  true,
			CompletionReport: report,
		}
		won, err := h.Workers.Queue.Complete(ctx, claimed, result)
		testutil.FailErr(t, "complete fanout worker", err)
		if !won {
			t.Fatalf("fanout worker %d/%d claim lost", i+1, len(legs))
		}
		testutil.FailErr(t, "bridge OnWorkerComplete", bridge.OnWorkerComplete(ctx, claimed.ID, result))
		testutil.FailErr(t, "MarkOutcomeDelivered", h.Workers.Queue.MarkOutcomeDelivered(ctx, claimed.ID))
		bridge.OnOutcomeDelivered(ctx, *claimed)
		if i < len(legs)-1 {
			run, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
			testutil.FailErr(t, "get run after partial fanout settle", err)
			if run.CurrentPhase != holdPhase {
				t.Fatalf("phase after %d/%d workers settled = %q, want %q to hold until all workers finish", i+1, len(legs), run.CurrentPhase, holdPhase)
			}
		}
	}
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, runID, nextPhase)
}

// completeQueuedFixtureWork settles earlier stubbed legs before the target reviewer.
func completeQueuedFixtureWork(t *testing.T, h *Harness, ctx context.Context, projectID, target string) {
	t.Helper()
	for {
		claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: projectID, ClaimedBy: "review-fixture", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim fixture work", err)
		if claimed == nil {
			t.Fatalf("fixture task %s is not claimable", target)
		}
		report := &api.WorkerCompletionReport{LegStatus: "complete"}
		if claimed.WorkflowRunID != "" {
			assignment, err := h.Workflows.Manager.Assignments.TaskCoverageAssignment(ctx, claimed)
			testutil.FailErr(t, "load fixture coverage assignment", err)
			if assignment != nil && assignment.CoverageRequired {
				report.CoverageReview = coverageReviewFixture(assignment.Subject.Facts)
			}
		}
		won, err := h.Workers.Queue.Complete(ctx, claimed, api.WorkerResult{Status: "complete", CompletionReport: report})
		testutil.FailErr(t, "complete fixture work", err)
		if !won {
			t.Fatal("fixture claim lost")
		}
		testutil.FailErr(t, "deliver fixture outcome", h.Workers.Queue.MarkOutcomeDelivered(ctx, claimed.ID))
		if claimed.ID == target {
			return
		}
	}
}

func coverageReviewFixture(facts reviewcoverage.Facts) *api.CoverageReview {
	review := api.CoverageReview{Revision: facts.Revision}
	for _, rows := range [][]reviewcoverage.Fact{facts.Obligations, facts.Gaps} {
		for _, fact := range rows {
			// This wiring fixture settles scanners as failed and stubs worker execution.
			disposition := reviewcoverage.EssentialOpen
			assessment := api.CoverageAssessment{ID: fact.ID, Disposition: disposition,
				Reason:        "The fixture does not execute the required scans or survey workers.",
				CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "survey#1"}}}
			for _, obligation := range facts.Obligations {
				assessment.Obligations = append(assessment.Obligations, obligation.ID)
			}
			review.Assessments = append(review.Assessments, assessment)
		}
	}

	return &review
}

func RoutingTurnHistory(history []api.Message, prompt string) []api.Message {
	out := append([]api.Message(nil), history...)
	msg := api.Message{
		Role:       api.MessageRoleUser,
		Origin:     api.MessageOriginUser,
		Visibility: api.MessageVisibilityTranscript,
		Content:    prompt,
	}
	if prompt == surface.HostLoopWakeSentinel {
		msg.Origin = api.MessageOriginHost
		msg.Visibility = api.MessageVisibilityInternal
		msg.Kind = api.MessageKindHostLoopWake
	}
	return append(out, msg)
}

func RunSource(run *api.WorkflowRun) anchor.RunSource {
	if run == nil {
		return nil
	}
	return testRunSource{
		workflowID:      run.WorkflowID,
		workflowVersion: run.WorkflowVersion,
	}
}

type testRunSource struct {
	workflowID      string
	workflowVersion string
}

func (s testRunSource) WorkflowIdentity() (string, string) {
	return s.workflowID, s.workflowVersion
}

func CompleteCoverageReview(facts reviewcoverage.Facts, citation api.CitationGroundingCitedEvidence) *api.CoverageReview {
	review := &api.CoverageReview{Revision: facts.Revision}
	for _, fact := range facts.Obligations {
		review.Assessments = append(review.Assessments, api.CoverageAssessment{ID: fact.ID, Disposition: reviewcoverage.Satisfied, Reason: "Required source scope and recorded outcomes were independently reviewed.", CitedEvidence: []api.CitationGroundingCitedEvidence{citation}})
	}
	return review
}
