package wiring

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/report"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/workflowrowstest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSecuritySurveyCompletesWithFullCoverageWithoutRepeatingWork(t *testing.T) {
	var h *Harness
	var mu sync.Mutex
	calls := map[string]int{}
	reportBody := ""
	parentID := ""
	mock := llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{Fallback: func(ctx context.Context, _ llmtest.Snapshot) modelcall.Completion {
		jobID := workercontext.Job(ctx)
		mu.Lock()
		calls[jobID]++
		turn := calls[jobID]
		body := reportBody
		mu.Unlock()
		if jobID == "" {
			if turn == 1 {
				snap, snapErr := progress.NewSQLStore(h.DB, sessionstore.NewSQL(h.DB)).Snapshot(ctx, parentID)
				if snapErr != nil {
					t.Errorf("snapshot: %v", snapErr)
					return modelcall.Completion{}
				}
				updates := make([]any, 0, len(snap.Rows))
				for _, r := range snap.Rows {
					if r.State == progress.ProgressStatePending {
						updates = append(updates, map[string]any{"id": r.ID, "state": "done"})
					}
				}
				return modelcall.Completion{ToolCalls: []api.ToolCall{{ID: uuid.NewString(), Name: "update_progress", Args: map[string]any{"update": updates}}}}
			}
			return modelcall.Completion{Content: body}
		}
		task, ok := h.Workers.Tasks.Get(jobID)
		if !ok {
			t.Errorf("worker %s missing", jobID)
			return modelcall.Completion{}
		}
		// The web researcher gathers web evidence; source reviewers read the source.
		researcher := task.AgentType == "web-researcher"
		if turn == 1 {
			if researcher {
				return modelcall.Completion{ToolCalls: []api.ToolCall{{ID: uuid.NewString(), Name: "web_search", Args: map[string]any{"query": "audit package trust boundary advisories"}}}}
			}
			return modelcall.Completion{ToolCalls: []api.ToolCall{{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "cat audit.go"}}}}
		}
		args := map[string]any{"leg_status": "complete", "brief": "Reviewed the assigned boundary.", "objectives_met": []any{"Account for the assigned boundary"}, "findings": []any{map[string]any{"path": "audit.go", "line": 1, "excerpt": "package audit"}}}
		if researcher {
			args = map[string]any{"leg_status": "complete", "brief": "Checked published guidance for the assigned boundary.", "objectives_met": []any{"Account for the assigned boundary"}, "cited_urls": []any{surveyAdvisoryURL}}
		}
		assignment, err := h.Workflows.Manager.Assignments.TaskCoverageAssignment(ctx, task)
		if err != nil {
			t.Errorf("review assignment: %v", err)
			return modelcall.Completion{}
		}
		if assignment != nil && assignment.CoverageRequired {
			args["coverage_review"] = CompleteCoverageReview(assignment.Subject.Facts, api.CitationGroundingCitedEvidence{Path: "audit.go", Line: 1, Excerpt: "package audit"})
		}
		return modelcall.Completion{ToolCalls: []api.ToolCall{{ID: uuid.NewString(), Name: "complete_leg", Args: args}}}
	}})
	h = BuildForTest(t, WithLLMClient(mock), WithoutCoordinatorLoop(), WithWebResearchExchange(surveyAdvisoryExchange))
	ctx := h.OwnerCtx(t, t.Context())
	for _, setting := range []struct{ method, path, body string }{
		{http.MethodPut, "/v1/web-research/providers/brave/credential", `{"api_key":"survey-journey-test-key"}`},
		{http.MethodPatch, "/v1/settings/web-research", `{"enabled_providers":["brave"]}`},
	} {
		request := httptest.NewRequest(setting.method, setting.path, strings.NewReader(setting.body)).WithContext(ctx)
		request.Header.Set("Authorization", "Bearer "+h.APIToken)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		h.Server.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", setting.method, setting.path, response.Code, response.Body.String())
		}
	}
	dir := h.ProjectDir(t, "complete-survey")
	testutil.FailErr(t, "write survey input", os.WriteFile(filepath.Join(dir, "audit.go"), []byte("package audit\n"), 0600))
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureVet}, dir)
	testutil.FailErr(t, "create survey", err)
	parentID = sess.ID
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "security-survey", WorkflowVersion: "2.0.1", Request: "Review each trust boundary."})
	testutil.FailErr(t, "start survey", err)
	scans := scan.NewSQLStore(h.DB)
	inventory, err := scans.Reads.ListByWorkflowRunID(ctx, run.ID)
	testutil.FailErr(t, "read scan obligations", err)
	if len(inventory) == 0 {
		t.Fatal("scan inventory missing")
	}
	for range inventory {
		claimed, err := scans.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim scan", err)
		won, err := scans.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{ScannedPaths: []string{"audit.go"}, Categories: claimed.Categories})
		testutil.FailErr(t, "complete scan", err)
		if !won {
			t.Fatal("scan claim lost")
		}
	}
	testutil.FailErr(t, "settle scanner obligation", h.Workflows.Manager.Obligations.RecordObligationTerminal(ctx, run.ID, scan.WorkflowObligationKind))
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "plan")
	call := WiringToolContext(sess.ID, dir)
	call.Identity.ProjectID, call.Identity.Agent = sess.ProjectID, "coordinator"
	testutil.FailErr(t, "resolve source root", h.DB.QueryRowContext(ctx, "SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1", sess.ProjectID).Scan(&call.Source.ActiveRootID))
	call.Source.Roots[0].ID = call.Source.ActiveRootID
	invoke := func(name string, args map[string]any) string {
		t.Helper()
		call.Identity.ToolCallID = uuid.NewString()
		out, err := h.ToolRegistry.Run(ctx, name, args, call)
		if reject := toolrejection.AsToolReject(err); reject != nil {
			t.Fatalf("invoke %s: %s %+v", name, reject.Code, reject.Data)
		}
		testutil.FailErr(t, "invoke "+name, err)
		return out
	}
	var legs []map[string]any
	for i := 1; i <= 5; i++ {
		legs = append(legs, map[string]any{"agent_type": "security-reviewer", "subject": fmt.Sprintf("Boundary %d", i), "prompt": "Review the assigned boundary.", "done_when": []any{"Account for the assigned boundary"}})
	}
	fanoutPlanned := func() bool {
		t.Helper()
		vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "read plan gates", err)
		gates, _ := vars["gates"].(map[string]any)
		return gates["fanout_planned"] == true
	}
	rows := workflowrowstest.New(t, h.DB, h.Workflows.Manager)
	// The plan phase refuses a plan without a threat model and leaves its gate shut.
	_, err = rows.Insert(ctx, sess.ID, runrows.PlanLeg, legs...)
	workflowrowstest.RequireRefusal(t, err, policycode.WorkflowFanoutInvalid)
	if fanoutPlanned() {
		t.Fatal("a plan without a threat model opened the fanout gate")
	}
	legs[0]["threat_model"] = "Local application reading untrusted project content."
	_, err = rows.Insert(ctx, sess.ID, runrows.PlanLeg, legs...)
	testutil.FailErr(t, "plan the survey", err)
	if !fanoutPlanned() {
		t.Fatal("plan with a threat model left the fanout gate shut")
	}
	_, err = h.Workflows.Manager.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "enter planned execution", err)
	for i := 1; i <= 5; i++ {
		invoke("task", map[string]any{"workflow_work_id": fmt.Sprintf("leg-%d", i), "prompt": "Review the assigned boundary."})
	}
	testutil.FailErr(t, "execute survey workers", DrainPendingWorkerJobs(ctx, h, sess.ProjectID, ""))
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "claims")
	surveyTasks, err := h.Workers.Tasks.ListByWorkflowRunID(ctx, run.ID)
	testutil.FailErr(t, "read survey workers", err)
	if len(surveyTasks) != 5 {
		t.Fatalf("survey workers=%d", len(surveyTasks))
	}
	surveyCitation := api.CitationGroundingCitedEvidence{Handle: surveyTasks[0].ChildSessionID + ":read#1", Path: "audit.go", Excerpt: "package audit"}
	coverage := func() map[string]any {
		current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "read coverage phase", err)
		manifest, err := h.Workflows.Manager.Resolver.ForRun(ctx, current)
		testutil.FailErr(t, "read coverage manifest", err)
		facts, err := h.Workflows.Manager.Coverage.CoverageFacts(ctx, current, manifest)
		testutil.FailErr(t, "read coverage facts", err)
		if len(facts.Gaps) != 0 {
			t.Fatalf("normal run has coverage gaps: %+v", facts.Gaps)
		}
		raw, err := json.Marshal(CompleteCoverageReview(facts, surveyCitation))
		testutil.FailErr(t, "encode coverage review", err)
		var value map[string]any
		testutil.FailErr(t, "decode coverage arguments", json.Unmarshal(raw, &value))
		return value
	}
	submit := func(verdict map[string]any, cited, urls []any) {
		t.Helper()
		row := map[string]any{"verdict": verdict}
		if len(cited) > 0 {
			row["cited_evidence"] = cited
		}
		if len(urls) > 0 {
			row["cited_urls"] = urls
		}
		results, err := rows.Insert(ctx, sess.ID, runrows.GiveVerdict, row)
		if err != nil || results[0].Outcome != "accepted" {
			reject := workflowrowstest.Refusal(err)
			t.Fatalf("verdict results = %+v, error %v, refusal %+v", results, err, reject)
		}
	}
	submit(map[string]any{"verdict": "CLAIMED", "threat_model": "Local application reading untrusted project content.", "claims": []any{}, "set_asides": []any{}, "coverage": coverage()}, nil, nil)
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "challenge")
	for _, agent := range []string{"skeptic", "web-researcher"} {
		invoke("task", map[string]any{"workflow_work_id": "review/" + agent, "agent_type": agent, "brief": map[string]any{"goal": "Independently review coverage", "done_when": []any{"Account for the assigned boundary"}}, "prompt": "Independently review the assigned coverage and source evidence.", "scope": map[string]any{"mode": "read"}})
	}
	testutil.FailErr(t, "execute independent review", DrainPendingWorkerJobs(ctx, h, sess.ProjectID, ""))
	tasks, err := h.Workers.Tasks.ListByWorkflowRunID(ctx, run.ID)
	testutil.FailErr(t, "read completed work", err)
	// Each reviewer is cited through what it observed: the skeptic's source read
	// and the web researcher's search result.
	var citations, urls []any
	for _, task := range tasks {
		switch {
		case task.WorkflowPhase != "challenge":
		case task.AgentType == "web-researcher":
			urls = append(urls, surveyAdvisoryURL)
		default:
			citations = append(citations, map[string]any{"handle": task.ChildSessionID + ":read#1", "path": "audit.go", "excerpt": "package audit"})
		}
	}
	submit(map[string]any{"verdict": "CHALLENGED", "challenges": []any{}, "set_asides": []any{}, "coverage": coverage()}, citations, urls)
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "report")
	manifest, err := h.Workflows.Manager.Resolver.ForRunID(ctx, run.ID)
	testutil.FailErr(t, "load report brief", err)
	levels := manifest.ReportBrief().LevelLabels()
	raw, err := json.Marshal(map[string]any{"rating": map[string]any{"level": levels[len(levels)-1], "why": "All required work completed without a supported finding."}, "findings": []any{}, "set_asides": []any{}})
	testutil.FailErr(t, "encode final report", err)
	mu.Lock()
	reportBody = "Reviewed all five assigned boundaries and independently checked the coverage [" + surveyCitation.Handle + ` audit.go:1 "package audit"]. No security issue was found in the fixture.` + "\n\n```json\n" + string(raw) + "\n```"
	mu.Unlock()
	h.Sessions.Manager.Runner.Coordinator.Kicks().ClearPending(sess.ID)
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Deliver the completed security assessment.")
	testutil.FailErr(t, "deliver survey report", err)
	current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "read finished survey", err)
	if current.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("workflow status=%s phase=%s", current.Status, current.CurrentPhase)
	}
	input, available, err := h.Server.Admin.Workflow.Reports.BuildRunReportInput(ctx, run.ID)
	testutil.FailErr(t, "assemble accepted report", err)
	if !available || input.Completeness() != report.CompletenessComplete {
		detail, _ := json.Marshal(input)
		t.Fatalf("report available=%t completeness=%s input=%s", available, input.Completeness(), detail)
	}
	workforce := []report.ReportAgentCount{{Type: "security-reviewer", Legs: 5}, {Type: "skeptic", Legs: 1}, {Type: "web-researcher", Legs: 1}}
	if input.Workforce == nil || !slices.Equal(input.Workforce.Agents, workforce) {
		t.Fatalf("report workforce=%+v, want agents %+v", input.Workforce, workforce)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/workflow-runs/"+run.ID+"/report", nil).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer "+h.APIToken)
	response := httptest.NewRecorder()
	h.Server.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !bytes.HasPrefix(response.Body.Bytes(), []byte("%PDF-")) {
		t.Fatalf("report response=%d %s", response.Code, response.Body.String())
	}
	if len(tasks) != 7 {
		t.Fatalf("worker count=%d, want five survey workers and two reviewers", len(tasks))
	}
	mu.Lock()
	defer mu.Unlock()
	for _, task := range tasks {
		if calls[task.ID] != 2 {
			t.Fatalf("worker %s needed %d calls, want one read and one completion", task.ID, calls[task.ID])
		}
	}
	if calls[""] != 2 {
		t.Fatalf("coordinator calls=%d, want one progress update and one report", calls[""])
	}

}

const surveyAdvisoryURL = "https://security.example/advisories/audit-boundaries"

// surveyAdvisoryExchange answers the web researcher's search with one result.
func surveyAdvisoryExchange(context.Context, outboundhttp.Request) (outboundhttp.Response, error) {
	return outboundhttp.Response{Status: http.StatusOK, Body: []byte(`{"web":{"results":[{"url":"` + surveyAdvisoryURL + `","title":"Audit boundaries","description":"Guidance for reviewing audit trust boundaries."}]}}`)}, nil
}
