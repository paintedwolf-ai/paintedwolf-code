package closeoutevidence

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func (c *Service) LoadLedger(ctx context.Context, sessionID string) (evidence.Ledger, error) {
	return c.evidenceStore.LoadLedger(ctx, sessionID)
}

func (c *Service) WorkerLegs(ctx context.Context, parentSessionID string, since time.Time) ([]guidance.EvidenceLeg, error) {
	tasks, undated, err := c.tasks(ctx, parentSessionID, since)
	if err != nil {
		return nil, err
	}
	legs := make([]guidance.EvidenceLeg, 0, len(tasks))
	for _, task := range tasks {
		if child := strings.TrimSpace(task.ChildSessionID); child != "" {
			legs = append(legs, guidance.EvidenceLeg{
				ChildSessionID: child, LegID: strings.TrimSpace(task.LegID),
				Undated: undated[task.ID],
			})
		}
	}
	return legs, nil
}

func (c *Service) WatchMatches(ctx context.Context, sessionID string, since time.Time) ([]string, error) {
	if c == nil || c.watchMatches == nil {
		return nil, nil
	}
	return c.watchMatches.CommittedWatchMatchHandles(ctx, sessionID, since)
}

// Tasks uses workflow ownership when present and intent time otherwise. A job
// whose creation date cannot be read stays in the list.
func (m *Service) Tasks(ctx context.Context, sessionID string, since time.Time) ([]api.WorkerTask, error) {
	tasks, _, err := m.tasks(ctx, sessionID, since)
	return tasks, err
}

// tasks also names the jobs whose place before or after since is unknown.
func (m *Service) tasks(ctx context.Context, sessionID string, since time.Time) ([]api.WorkerTask, map[string]bool, error) {
	if m == nil || m.workers == nil || (m.sessionStore == nil || m.evidenceStore == nil) {
		return nil, nil, nil
	}
	parent, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	runID := ""
	if m.workflows != nil {
		run, err := m.workflows.ActiveBySession(ctx, sessionID)
		if err != nil {
			return nil, nil, err
		}
		if run != nil && !runstate.IsAmbientRun(run) {
			runID = run.ID
		}
	}
	tasks, err := m.workers.ListBySession(ctx, parent.ProjectID, sessionID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]api.WorkerTask, 0, len(tasks))
	undated := map[string]bool{}
	for _, task := range tasks {
		if runID != "" {
			if task.WorkflowRunID != runID {
				continue
			}
		} else if !since.IsZero() {
			if task.CreatedAt.IsZero() {
				undated[task.ID] = true
			} else if task.CreatedAt.Before(since) {
				continue
			}
		}
		out = append(out, task)
	}
	return out, undated, nil
}
