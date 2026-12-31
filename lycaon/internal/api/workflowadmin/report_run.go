package workflowadmin

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/report"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Reports) HandleGetWorkflowRunReport(w http.ResponseWriter, r *http.Request) {
	input, ok, err := s.BuildRunReportInput(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		s.RunControl.writeRunLookupError(w, r, err)
		return
	}
	if !ok {
		s.responses.Fail(w, wire.ApiErrorCodeReportNotFound, "workflow report is not available for this run")
		return
	}
	s.serveReportPDF(w, r, input)
}

// BuildRunReportInput assembles a workflow run's declared deliverable from
// run-scoped records only; the manifest control gates the document.
func (s *Reports) BuildRunReportInput(ctx context.Context, runID string) (report.ReportInput, bool, error) {
	run, err := s.Workflows.Store.Runs.Get(ctx, runID)
	if err != nil {
		return report.ReportInput{}, false, err
	}
	if run == nil {
		return report.ReportInput{}, false, nil
	}
	if !run.Status.IsTerminal() && run.PauseReason != runstate.ReviewBlockedReason {
		return report.ReportInput{}, false, nil
	}

	manifest, reportEnabled, err := s.reportManifest(ctx, run)
	if err != nil {
		return report.ReportInput{}, false, err
	}
	if !reportEnabled {
		return report.ReportInput{}, false, nil
	}

	if run.PauseReason == runstate.ReviewBlockedReason || run.Status == wire.WorkflowRunStatusCanceled {
		input, ok, err := s.blockedRunReport(ctx, run, manifest)
		if err != nil || ok {
			return input, ok, err
		}
	}
	msgs, err := s.TranscriptStore.GetMessages(ctx, run.SessionID)
	if err != nil {
		return report.ReportInput{}, false, err
	}
	completion := lastRunCompletionReport(msgs, run.ID)
	if completion == nil {
		return report.ReportInput{}, false, nil
	}
	sess, _ := s.SessionStore.Get(ctx, run.SessionID)

	projectName, roots := s.reportProject(ctx, run.ProjectID)
	name := strings.TrimSpace(manifest.Name)
	if name == "" {
		name = strings.TrimSpace(manifest.ID)
	}
	if name == "" {
		name = strings.TrimSpace(run.WorkflowID)
	}

	phaseVerdicts, err := workflowpresentation.ReviewVerdicts(ctx, s.Workflows.Verdicts, run, manifest)
	if err != nil {
		return report.ReportInput{}, false, err
	}
	claims := workflowpresentation.ReconcileClaims(phaseVerdicts)
	verdicts, channels, verdictURLs := projectVerdicts(phaseVerdicts)
	cites := append(closeoutCitations(completion.Grounding), verdictCitations(verdicts, channels)...)
	evidenceRows, evidenceTotal := evidenceFromGrounding(completion.Grounding, cites)
	var workers []wire.WorkerTask
	if s.Tasks != nil {
		if workers, err = s.Tasks.ListByWorkflowRunID(ctx, run.ID); err != nil {
			return report.ReportInput{}, false, err
		}
	}
	completedAt, err := reportCompletedAt(run)
	if err != nil {
		return report.ReportInput{}, false, err
	}
	findings := reportFindings(completion, manifest.ReportBrief(), claims)
	unreported := reportUnreported(findings, claims)

	input := report.ReportInput{
		ReportHeader: report.ReportHeader{
			Title:       name,
			Headline:    reportHeadline(completion),
			RunID:       run.ID,
			Project:     projectName,
			StartedAt:   reportStartedAt(run),
			CompletedAt: completedAt,
			Workflow:    &report.ReportWorkflow{ID: strings.TrimSpace(run.WorkflowID), Version: strings.TrimSpace(run.WorkflowVersion)},
			Workforce:   workforceFor(sess, workers),
			Summary:     reportSummary(completion),
		},
		Synthesis:        completion.Content,
		Findings:         findingRows(findings),
		FindingsLabel:    manifest.ReportFindingsLabel(),
		Limits:           reportLimits(completion),
		Brief:            reportBrief(manifest.ReportBrief(), findings, claims, unreported, completion.CompletionReport.Rating),
		Ask:              reportAsk(completion.CompletionReport),
		UnreportedClaims: len(unreported),
		Defects:          reportDefects(completion.CompletionReport),
		Claims:           reportClaims(claims),
		Verdicts:         verdicts,
		Evidence:         evidenceRows,
		EvidenceTotal:    evidenceTotal,
		Sources:          sourcesFromGrounding(completion.Grounding, verdicts, verdictURLs),
	}

	vars, err := s.Runs.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return report.ReportInput{}, false, err
	}
	accepted, err := runstate.AcceptedReviewInputsFromVars(vars, manifest)
	if err != nil {
		return report.ReportInput{}, false, err
	}
	var scans []wire.CodeScan
	if accepted != nil {
		scans = accepted.Snapshot.Scans
	} else if s.Scans != nil {
		scans, err = s.Scans.ListByWorkflowRunID(ctx, run.ID)
		if err != nil {
			return report.ReportInput{}, false, err
		}
	}
	rows, rules, scanSummary, headSHA := summarizeScans(scans, roots)
	input.ScanRows = rows
	input.ScanRules = rules
	input.Scan = scanSummary
	input.HeadSHA = headSHA

	var account runAccount
	if accepted != nil {
		account.accountWorkers(manifest, accepted.Snapshot.Vars, accepted.Snapshot.Workers)
	} else if err := s.workAccount(ctx, &account, run, manifest); err != nil {
		return report.ReportInput{}, false, err
	}
	account.claimAccount(manifest, claims)
	account.scanAccount(scans, completion.CompletionReport, claims, workflowpresentation.RunSetAsides(phaseVerdicts))
	input.Coverage = account.coverage
	input.Gaps = account.gaps
	input.Checks = account.checks
	input.Inventory = account.inventory
	if err := appendCoverageReview(ctx, &input, s.Workflows.Coverage, run, manifest, phaseVerdicts); err != nil {
		return report.ReportInput{}, false, err
	}
	input.Artifacts = s.artifactsForRun(ctx, run, msgs)
	return input, true, nil
}

func (s *Reports) artifactsForRun(ctx context.Context, run *wire.WorkflowRun, msgs []wire.Message) []report.ReportArtifact {
	if s.VisualStore == nil || run == nil {
		return nil
	}
	root := strings.TrimSpace(run.SessionID)
	if root == "" {
		return nil
	}
	ids := artifactIDsForRun(msgs, run.ID)
	if listed, err := s.VisualStore.ListTree(ctx, root); err == nil {
		for _, item := range listed {
			itemRun := strings.TrimSpace(item.WorkflowRunID)
			// Only stamped list rows — unstamped ids come from transcript visuals.
			if itemRun == "" || itemRun != run.ID {
				continue
			}
			ids = append(ids, strings.TrimSpace(item.ID))
		}
	}
	seen := map[string]struct{}{}
	var out []report.ReportArtifact
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		res := s.VisualStore.Resolve(ctx, root, id)
		if !res.IsPresent() {
			continue
		}
		meta := res.Meta()
		caption := strings.TrimSpace(meta.Caption)
		if caption == "" {
			caption = id
		}
		out = append(out, report.ReportArtifact{
			ID:             id,
			Caption:        caption,
			EvidenceHandle: strings.TrimSpace(meta.EvidenceHandle),
			Mime:           strings.TrimSpace(meta.Mime),
			Bytes:          append([]byte(nil), res.Bytes()...),
		})
	}
	return out
}

func artifactIDsForRun(msgs []wire.Message, runID string) []string {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, msg := range msgs {
		if strings.TrimSpace(msg.WorkflowRunID) != runID {
			continue
		}
		if msg.ToolResult == nil || msg.ToolResult.Visual == nil {
			continue
		}
		id := strings.TrimSpace(msg.ToolResult.Visual.ID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (s *Reports) reportManifest(ctx context.Context, run *wire.WorkflowRun) (workflowdef.Manifest, bool, error) {
	m, err := s.Workflows.Resolver.ForRunID(ctx, run.ID)
	if err != nil {
		return workflowdef.Manifest{}, false, err
	}
	available, err := s.Workflows.Presentation.ReportAvailable(ctx, run.ID)
	return m, available, err
}

// reportProject returns the project's name, or its id where it has none or
// cannot be read, and its folders.
func (s *Reports) reportProject(ctx context.Context, projectID string) (string, []project.Root) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return projectID, nil
	}
	p, err := s.Projects.Get(ctx, projectID)
	if err != nil || p == nil {
		return projectID, nil
	}
	if name := strings.TrimSpace(p.Name); name != "" {
		return name, p.Roots
	}
	return projectID, p.Roots
}

func reportStartedAt(run *wire.WorkflowRun) string {
	if run.CreatedAt.IsZero() {
		return ""
	}
	return run.CreatedAt.UTC().Format(time.RFC3339)
}

// reportCompletedAt is when the run reached its terminal status, which the
// store records with every terminal transition.
func reportCompletedAt(run *wire.WorkflowRun) (string, error) {
	if run.CompletedAt == nil || run.CompletedAt.IsZero() {
		return "", fmt.Errorf("terminal workflow run %s has no completion time", run.ID)
	}
	return run.CompletedAt.UTC().Format(time.RFC3339), nil
}

// lastRunCompletionReport returns the newest report stating run scope for this
// run. Phase reports of the same run state phase scope and are skipped.
func lastRunCompletionReport(msgs []wire.Message, runID string) *wire.Message {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if strings.TrimSpace(msgs[i].WorkflowRunID) != runID {
			continue
		}
		if !isRenderableCompletionReport(msgs[i]) {
			continue
		}
		return &msgs[i]
	}
	return nil
}

// workforceFor states what produced the work: the session's model, and the
// worker legs that ran, counted by agent type in first-seen order. A leg counts
// once however often it was attempted, and not at all if no worker started it.
func workforceFor(sess *wire.Session, tasks []wire.WorkerTask) *report.ReportWorkforce {
	out := &report.ReportWorkforce{}
	if sess != nil {
		out.Provider = strings.TrimSpace(sess.ProviderID)
		out.Model = strings.TrimSpace(sess.Model)
	}
	at := map[string]int{}
	counted := map[string]bool{}
	for _, task := range tasks {
		agent, leg := strings.TrimSpace(task.AgentType), runstate.TaskLegKey(task)
		// Every claim raises Attempt; a resumed worker's start time is cleared.
		if agent == "" || task.Attempt == 0 || counted[leg] {
			continue
		}
		counted[leg] = true
		i, ok := at[agent]
		if !ok {
			i = len(out.Agents)
			at[agent] = i
			out.Agents = append(out.Agents, report.ReportAgentCount{Type: agent})
		}
		out.Agents[i].Legs++
	}
	if out.Provider == "" && out.Model == "" && len(out.Agents) == 0 {
		return nil
	}
	return out
}
