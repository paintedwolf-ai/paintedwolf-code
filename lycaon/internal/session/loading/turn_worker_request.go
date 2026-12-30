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
	// Continuation jobs leave Prompt empty; return the worker's standing brief
	// from its records and never fall back to job.Brief (which holds a work ID
	// for planned workers).
	if strings.TrimSpace(job.Prompt) == "" {
		if m.workerBriefs == nil {
			return "", false, nil
		}
		return m.workerBriefs(ctx, jobID)
	}
	// Delegation jobs keep the leg prompt; direct task jobs keep the charter
	// goal in Brief and a host-rendered assignment in Prompt.
	text := strings.TrimSpace(job.Brief)
	if job.LegID != "" {
		text = strings.TrimSpace(job.Prompt)
	}
	return text, text != "", nil
}
