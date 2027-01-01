package loading

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerRequest reads the assignment from its recorded job binding,
// before host-rendered operating instructions consume the model's input budget.
func (m *Service) WorkerRequest(ctx context.Context, sess *api.Session, jobID, openingID string, history []api.Message) (string, bool, error) {
	if jobID == "" {
		for _, msg := range history {
			if msg.ID == openingID {
				jobID = msg.WorkerID
				break
			}
		}
	}
	if m.workerQueue == nil || jobID == "" {
		return "", false, nil
	}
	job, ok, err := m.workerQueue.ReadTask(ctx, jobID)
	if err != nil {
		return "", false, err
	}
	if !ok || job == nil || job.ChildSessionID != sess.ID || job.ParentSessionID != sess.ParentSessionID || job.AgentType != sess.AgentType {
		return "", false, nil
	}
	prompt := strings.TrimSpace(job.Prompt)
	// Delegation jobs keep the leg prompt.
	if prompt != "" && job.LegID != "" {
		return prompt, true, nil
	}
	// The worker's records say what a round works on once its brief is done.
	if m.workerBriefs != nil {
		if text, ok, err := m.workerBriefs(ctx, jobID); ok || err != nil {
			return text, ok, err
		}
	}
	// Continuation jobs leave Prompt empty. Their Brief may hold a work ID, which
	// is no request.
	if prompt == "" {
		return "", false, nil
	}
	text := strings.TrimSpace(job.Brief)
	return text, text != "", nil
}
