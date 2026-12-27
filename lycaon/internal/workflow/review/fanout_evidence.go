package review

import (
	"context"
	"fmt"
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
}

func (m *ReviewEvidence) StampEvidence(ctx context.Context, run *api.WorkflowRun) error {
	if m == nil || run == nil || m.TranscriptStore == nil {
		return nil
	}
	expectedRev := run.Revision
	updated, err := m.Vars.Stamp(ctx, run.ID, func(ctx context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if expectedRev > 0 && current.Revision != expectedRev {
			return vars, false, nil
		}
		if digest := compileReviewLoopDigest(ctx, m, current); digest != "" {
			vars = runstate.SetHostVar(vars, "evidence_digest", digest)
			vars = runstate.CarryPhaseWakeRevision(vars, current)
			return vars, true, nil
		}
		return vars, false, nil
	})
	if err == nil && updated != nil && (expectedRev == 0 || updated.Revision == expectedRev+1) {
		*run = *updated
	}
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
	if m.TranscriptStore != nil {
		msgs, err := m.TranscriptStore.GetMessages(ctx, run.SessionID)
		if err == nil {
			if cites := formatWorkerCitationDigest(msgs); cites != "" {
				blocks = append(blocks, cites)
			}
		}
	}
	return strings.TrimSpace(strings.Join(blocks, "\n\n"))
}

func formatWorkerCitationDigest(msgs []api.Message) string {
	since := api.UserIntentBoundary(msgs)
	var blocks []string
	for _, msg := range msgs[since:] {
		if msg.WorkerSummary == nil {
			continue
		}
		ws := msg.WorkerSummary
		if ws.Grounding == nil || len(ws.Grounding.CitedEvidence) == 0 {
			continue
		}
		var lines []string
		for _, c := range ws.Grounding.CitedEvidence {
			line := strings.TrimSpace(c.Path)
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
