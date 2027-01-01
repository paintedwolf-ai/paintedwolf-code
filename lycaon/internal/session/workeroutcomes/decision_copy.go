package workeroutcomes

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerDecisionSummaryRunes bounds decision-row questions.
const workerDecisionSummaryRunes = 160

// FormatWorkerDecision renders a pending coordinator decision.
func FormatWorkerDecision(ctx context.Context, agentType string, dec api.WorkerDecisionRequest) (summary, body string, err error) {
	agent := strings.TrimSpace(agentType)
	if agent == "" {
		agent = "worker"
	}
	question := strings.TrimSpace(dec.Question)
	summary = agent + " needs a decision: " + runeclamp.Clamp(question, workerDecisionSummaryRunes)
	body, err = guidance.RenderGuidance(ctx, "utility/worker-decision-request", map[string]any{
		"question": question, "options": dec.Options, "request_id": dec.DecisionID,
	})
	if err != nil {
		return "", "", fmt.Errorf("render the question of worker %s: %w", dec.WorkerID, err)
	}
	return summary, body, nil
}
