package wiring

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSecuritySurveyFanOutWorkflowEndToEnd(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "security-survey")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureVet}, dir)
	testutil.FailErr(t, "create session", err)

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "security-survey", WorkflowVersion: "2.0.1"})
	testutil.FailErr(t, "start security workflow", err)
	SettleScanObligationAndAdvance(t, h, ctx, run.ID, "plan")
	surveyLegs := []runstate.FanoutPlanLeg{
		{AgentType: "security-reviewer", Subject: "Dependencies", Prompt: "Survey dependency risk", DoneWhen: []string{"Account for dependency risk and unexamined scope"}},
		{AgentType: "security-reviewer", Subject: "Sign-in", Prompt: "Survey auth patterns", DoneWhen: []string{"Trace authentication boundaries and unexamined scope"}},
	}
	satisfyFanoutPlannedAndAdvance(t, h, ctx, sess, run.ID, surveyLegs, "HTTP service; unauthenticated clients on the public internet; session cookie is the auth boundary", "execute")
	satisfyWorkerCycleAndAdvance(t, h, ctx, sess, run.ID, dir, surveyLegs, "execute", "claims")

	assertManifestBoundSurface(t, h, ctx, sess, surface.HostLoopWakeSentinel, "review_adjudicate")

	h.Sessions.Manager.Runner.Coordinator.Kicks().ClearPending(sess.ID)

	claimed := map[string]string{
		"verdict":      "CLAIMED",
		"set_asides":   "[]",
		"threat_model": "HTTP service; unauthenticated clients on the public internet; session cookie is the auth boundary",
		"claims":       `[{"id":"c1","title":"Request id reaches a formatted SQL query","status":"claimed","statement":"SQLi in internal/store/query.go:88 — attacker-controlled id reaches Sprintf","cited_evidence":[{"path":"internal/store/query.go","line":88,"excerpt":"id reaches Sprintf in query.go:88"}]}]`,
	}
	// Coverage citations use production grounding.
	uncited := map[string]string{"verdict": "CLAIMED", "set_asides": "[]", "threat_model": claimed["threat_model"], "claims": `[{"id":"c1","title":"SQL injection","status":"claimed","statement":"SQLi"}]`}
	uncited["coverage"] = securityCoverageFixture(t, h, ctx, run.ID)
	out, err := h.Workflows.Manager.Verdicts.RecordReviewLoopVerdict(ctx, sess.ID, uncited, nil, nil)
	testutil.FailErr(t, "RecordReviewLoopVerdict uncited claims", err)
	if out.Valid || out.GroundingCode.IsZero() {
		t.Fatalf("unresolved coverage citations outcome = %+v, want grounding refusal", out)
	}

	testutil.FailErr(t, "seed survey evidence", h.Store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, evidence.Record{
		Handle: "survey#1", Path: "internal/store/query.go",
		Kind: "read", Shape: evidence.ShapeFileRegion, SourceTool: "read", Fidelity: evidence.FidelityStructured,
		LineRanges: []evidence.LineRange{{Start: 88, End: 88}},
		Body:       []string{"id reaches Sprintf in query.go:88"},
	}))
	claimed["coverage"] = securityCoverageFixture(t, h, ctx, run.ID)
	out, err = h.Workflows.Manager.Verdicts.RecordReviewLoopVerdict(ctx, sess.ID, claimed, nil, nil)
	testutil.FailErr(t, "RecordReviewLoopVerdict claims", err)
	if !out.Valid || !out.Terminal {
		t.Fatalf("claims verdict = %+v, want valid terminal outcome", out)
	}
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "challenge")

	skepticChild := appendSucceededReviewAgent(t, h, ctx, sess, "skeptic", "review/skeptic")
	researcherChild := appendSucceededReviewAgent(t, h, ctx, sess, "web-researcher", "review/web-researcher")

	investigateSecurityQuestion(t, h, ctx, sess, run.ID)

	// Claim ids link review outcomes to report findings.
	challenged := map[string]string{
		"verdict": "CHALLENGED",
		"challenges": `[{"id":"c1","status":"survives","statement":"the id still reaches Sprintf on every request",` +
			`"cited_evidence":[{"path":"internal/store/query.go","line":88,"excerpt":"id reaches Sprintf in query.go:88"}]}]`,
		"set_asides": `[]`,
	}
	challenged["coverage"] = securityCoverageFixture(t, h, ctx, run.ID)
	out, err = h.Workflows.Manager.Verdicts.RecordReviewLoopVerdict(ctx, sess.ID, challenged,
		[]api.CitationGroundingCitedEvidence{reviewerCitation(skepticChild, "skeptic"), reviewerCitation(researcherChild, "web-researcher")}, nil)
	testutil.FailErr(t, "RecordReviewLoopVerdict challenge", err)
	if !out.Valid || !out.Terminal {
		t.Fatalf("challenge verdict = %+v, want valid terminal outcome", out)
	}
	required := map[string]string{skepticChild: "skeptic", researcherChild: "web-researcher"}
	for _, id := range out.AcceptedWorkerJobs {
		job, ok := h.Workers.Tasks.Lookup(ctx, id)
		if !ok || job.ParentSessionID != sess.ID || job.ResultHandle == "" || job.ResultDisposition != api.WorkerResultAccounted {
			t.Fatalf("accepted result %q not accounted for: %+v", id, job)
		}
		if required[job.ChildSessionID] == job.AgentType {
			delete(required, job.ChildSessionID)
		}
	}
	if len(required) > 0 {
		t.Fatalf("missing accepted challenge results: %v", required)
	}
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "report")

	deliverTopologyReport(t, h, ctx, sess, run.ID)
}

func TestReconPackFanOutWorkflowEndToEnd(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "recon-pack")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)

	run := startWorkflowRunAt(t, h, ctx, sess, "recon-pack", "plan")
	reconLegs := []runstate.FanoutPlanLeg{
		{AgentType: "path-explorer", Subject: "Packages", Prompt: "List top-level packages", DoneWhen: []string{"Name every top-level package"}},
		{AgentType: "path-explorer", Subject: "Test entrypoints", Prompt: "Find test entrypoints", DoneWhen: []string{"Name every test entrypoint"}},
	}
	satisfyFanoutPlannedAndAdvance(t, h, ctx, sess, run.ID, reconLegs, "", "execute")
	satisfyWorkerCycleAndAdvance(t, h, ctx, sess, run.ID, dir, reconLegs, "execute", "reconcile")
	_, err = h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "report", workflowdef.TransitionActorCoordinator)
	testutil.FailErr(t, "FireTransition report", err)
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "report")

	deliverTopologyReport(t, h, ctx, sess, run.ID)
}

func TestBugbashWorkflowEndToEnd(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "bugbash")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)

	run := startTopologyWorkflowRun(t, h, ctx, sess, "bugbash")
	if run.CurrentPhase != "hunt" {
		t.Fatalf("phase = %q want hunt", run.CurrentPhase)
	}

	for _, stage := range []string{"hunt_correctness", "hunt_edges", "hunt_races"} {
		waitTopologyStageComplete(t, h.Workflows.Manager, run.ID, stage)
	}
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "triage")
	waitTopologyStageComplete(t, h.Workflows.Manager, run.ID, "triage")
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "expand")
	blueprintPath := filepath.Join(dir, filepath.FromSlash(run.BlueprintPath))
	testutil.FailErr(t, "create Bugbash blueprint dir", os.MkdirAll(filepath.Dir(blueprintPath), 0o755))
	testutil.FailErr(t, "write Bugbash blueprint", os.WriteFile(blueprintPath, []byte(conditionstest.PlanStub), 0o644))

	run, err = h.Workflows.Manager.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "advance written fix plan", err)
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}
	run, err = h.Workflows.Manager.Approvals.SyncHumanApproval(ctx, run.ID, dir, workflowdef.HashBlueprintContent(conditionstest.PlanStub))
	testutil.FailErr(t, "SyncHumanApproval approve", err)

	child, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "get implementation child", err)
	if child == nil || child.WorkflowID != "implement" || child.ParentRunID == nil || *child.ParentRunID != run.ID {
		t.Fatalf("active run = %+v want implementation child of %s", child, run.ID)
	}
	if child.BlueprintPath != run.BlueprintPath {
		t.Fatalf("child blueprint = %q want %q", child.BlueprintPath, run.BlueprintPath)
	}
	now := time.Now().UTC()
	child.Status, child.CompletedAt, child.UpdatedAt = api.WorkflowRunStatusComplete, &now, now
	testutil.FailErr(t, "complete implementation child", runstatetest.Save(ctx, h.Workflows.Manager.Store, child))
	_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, child.ID)
	testutil.FailErr(t, "resume bugbash after implementation", err)
	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "closeout")

	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	stages, _ := vars["topology_stages"].(map[string]any)
	for _, stage := range []string{"hunt_correctness", "hunt_edges", "hunt_races", "triage"} {
		entry, _ := stages[stage].(map[string]any)
		if entry == nil || entry["complete"] != true {
			t.Fatalf("topology_stages.%s = %v want complete", stage, entry)
		}
	}
}

func investigateSecurityQuestion(t *testing.T, h *Harness, ctx context.Context, sess *api.Session, runID string) {
	t.Helper()
	run, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "load question run", err)
	manifest, err := h.Workflows.Manager.Resolver.ForRunID(ctx, runID)
	testutil.FailErr(t, "load question manifest", err)
	facts, err := h.Workflows.Manager.Coverage.CoverageFacts(ctx, run, manifest)
	testutil.FailErr(t, "load question obligations", err)
	obligations := make([]string, 0, len(facts.Obligations))
	for _, fact := range facts.Obligations {
		obligations = append(obligations, fact.ID)
	}
	claims, err := json.Marshal([]workflowvalidation.VerdictClaim{{ID: "c1", Status: "unresolved", Statement: "Trace the request id into the query", Question: &workflowvalidation.ReviewQuestion{MissingFact: "Does the public handler pass the request id unchanged?", Obligations: obligations}, CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "survey#1"}}}})
	testutil.FailErr(t, "encode question", err)
	verdict := map[string]string{"verdict": "NEEDS_INVESTIGATION", "challenges": string(claims), "set_asides": "[]", "coverage": securityCoverageFixture(t, h, ctx, runID)}
	out, err := h.Workflows.Manager.Verdicts.RecordReviewLoopVerdict(ctx, sess.ID, verdict, nil, nil)
	testutil.FailErr(t, "register question", err)
	if !out.Valid || out.Terminal || out.Attempt != 0 {
		t.Fatalf("question registration = %+v", out)
	}
	verdict["verdict"] = "CHALLENGED"
	verdict["coverage"] = securityCoverageFixture(t, h, ctx, runID)
	out, err = h.Workflows.Manager.Verdicts.RecordReviewLoopVerdict(ctx, sess.ID, verdict, nil, nil)
	testutil.FailErr(t, "reject uninvestigated question", err)
	if out.Valid || out.QuestionIssue == nil || out.QuestionIssue.Code != policycode.SubmitVerdictReviewRequired || out.QuestionIssue.Data["reason"] != "review_not_started" {
		t.Fatalf("uninvestigated question outcome = %+v, want investigation-required rejection", out)
	}
	appendSucceededReviewAgent(t, h, ctx, sess, "repo-researcher", "question/c1")
	appendSucceededReviewAgent(t, h, ctx, sess, "skeptic", "question/c1/review")
}

func securityCoverageFixture(t *testing.T, h *Harness, ctx context.Context, runID string) string {
	t.Helper()
	run, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "load coverage run", err)
	manifest, err := h.Workflows.Manager.Resolver.ForRunID(ctx, runID)
	testutil.FailErr(t, "load coverage manifest", err)
	facts, err := h.Workflows.Manager.Coverage.CoverageFacts(ctx, run, manifest)
	testutil.FailErr(t, "load coverage facts", err)
	review := coverageReviewFixture(facts)
	raw, err := json.Marshal(review)
	testutil.FailErr(t, "marshal coverage review", err)
	return string(raw)
}
