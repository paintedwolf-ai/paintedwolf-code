package runstate

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

type FanoutLegCoverage struct {
	ID        string   `json:"id"`
	AgentType string   `json:"agent_type"`
	Subject   string   `json:"subject"`
	Attempts  []string `json:"attempts"`
	Status    string   `json:"status"`
	Settled   bool     `json:"settled"`
}

func taskLineageKey(task api.WorkerTask) string {
	if child := strings.TrimSpace(task.ChildSessionID); child != "" {
		return "session:" + child
	}
	return "job:" + task.ID
}

// TaskLegKey names the leg a worker job belongs to within its run. A planned
// leg keeps its name through every attempt, any other worker through every round.
func TaskLegKey(task api.WorkerTask) string {
	if work := strings.TrimSpace(task.WorkflowWorkID); work != "" {
		return "work:" + task.WorkflowPhase + "/" + work
	}
	return taskLineageKey(task)
}

func FanoutCoverage(plan FanoutPlan, tasks []api.WorkerTask, phase string) []FanoutLegCoverage {
	tasks = append([]api.WorkerTask(nil), tasks...)
	sort.Slice(tasks, func(i, j int) bool {
		if !tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].CreatedAt.Before(tasks[j].CreatedAt)
		}
		return tasks[i].ID < tasks[j].ID
	})
	out := make([]FanoutLegCoverage, 0, len(plan.Legs))
	for _, leg := range plan.Legs {
		entry := FanoutLegCoverage{ID: leg.ID, AgentType: leg.AgentType, Subject: leg.Subject, Status: "not_started"}
		lineageIndex := map[string]int{}
		for _, task := range tasks {
			if task.WorkflowWorkID != leg.ID || task.WorkflowPhase != phase {
				continue
			}
			key := taskLineageKey(task)
			if idx, exists := lineageIndex[key]; exists {
				entry.Attempts[idx] = task.ID
			} else {
				lineageIndex[key] = len(entry.Attempts)
				entry.Attempts = append(entry.Attempts, task.ID)
			}
			entry.Status = api.WorkerTaskLegStatus(task)
			entry.Settled = false
			if task.Status.IsTerminal() {
				if entry.Status == string(api.CompletionLegStatusComplete) {
					entry.Settled = true
				}
				if !entry.Settled && len(entry.Attempts) >= max(1, plan.MaxAttempts) {
					entry.Settled = true
				}
			}
		}
		out = append(out, entry)
	}
	return out
}
