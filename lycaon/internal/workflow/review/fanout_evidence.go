package review

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type TranscriptReader interface {
	GetMessages(context.Context, string) ([]api.Message, error)
}

type ReviewEvidence struct {
	Vars            *runstate.Variables
	TranscriptStore TranscriptReader
	EvidenceDigests []EvidenceDigestSource
	// WorkerTasks lists the jobs of a run. Only their reports reach its digest.
	WorkerTasks func(context.Context, string) ([]api.WorkerTask, error)
}

func (m *ReviewEvidence) StampEvidence(ctx context.Context, run *api.WorkflowRun, entryID int64) error {
	if m == nil || run == nil || m.TranscriptStore == nil {
		return nil
	}
	_, _, err := m.Vars.StampForPhaseEntry(ctx, run.ID, entryID, run.CurrentPhase, func(ctx context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if digest := compileReviewLoopDigest(ctx, m, current); digest != "" {
			vars = runstate.SetHostVar(vars, "evidence_digest", digest)
			return vars, true, nil
		}
		return vars, false, nil
	})
	return err
}

func compileReviewLoopDigest(ctx context.Context, m *ReviewEvidence, run *api.WorkflowRun) string {
	if m == nil || run == nil {
		return ""
	}
	var blocks []string
	for _, source := range m.EvidenceDigests {
		if source == nil {
			continue
		}
		if block := strings.TrimSpace(source(ctx, run.ID)); block != "" {
			blocks = append(blocks, block)
		}
	}
	cites, err := m.workerCitationDigest(ctx, run)
	if err != nil {
		slog.WarnContext(ctx, "review digest left out worker citations", "run_id", run.ID, "error", err)
	} else if cites != "" {
		blocks = append(blocks, cites)
	}
	return strings.TrimSpace(strings.Join(blocks, "\n\n"))
}

func (m *ReviewEvidence) workerCitationDigest(ctx context.Context, run *api.WorkflowRun) (string, error) {
	if m.TranscriptStore == nil || m.WorkerTasks == nil {
		return "", nil
	}
	tasks, err := m.WorkerTasks(ctx, run.ID)
	if err != nil || len(tasks) == 0 {
		return "", err
	}
	msgs, err := m.TranscriptStore.GetMessages(ctx, run.SessionID)
	if err != nil {
		return "", err
	}
	jobs := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		jobs[task.ID] = true
	}
	return formatWorkerCitationDigest(msgs, jobs), nil
}

// formatWorkerCitationDigest lists what the reports of the given jobs cite. A
// worker report carries its citations in its grounded findings.
func formatWorkerCitationDigest(msgs []api.Message, jobs map[string]bool) string {
	since := api.UserIntentBoundary(msgs)
	var blocks []string
	for _, msg := range msgs[since:] {
		if msg.WorkerSummary == nil || !jobs[msg.WorkerSummary.WorkerID] {
			continue
		}
		ws := msg.WorkerSummary
		if ws.Grounding == nil || len(ws.Grounding.Findings) == 0 {
			continue
		}
		var lines []string
		for _, c := range ws.Grounding.Findings {
			line := strings.TrimSpace(c.Path)
			if line == "" {
				line = strings.TrimSpace(c.Handle)
			}
			if c.Line > 0 {
				line += fmt.Sprintf(":%d", c.Line)
			}
			if ex := strings.TrimSpace(c.Excerpt); ex != "" {
				line += " — " + ex
			}
			if line != "" {
				lines = append(lines, "- "+line)
			}
		}
		if len(lines) == 0 {
			continue
		}
		label := strings.TrimSpace(ws.AgentType)
		if label == "" {
			label = "worker"
		}
		blocks = append(blocks, "## "+label+" citations\n"+strings.Join(lines, "\n"))
	}
	return strings.TrimSpace(strings.Join(blocks, "\n\n"))
}

type EvidenceDigestSource func(ctx context.Context, workflowRunID string) string
