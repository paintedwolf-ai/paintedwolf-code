package worker

// StartOutcome is what a start did, as typed facts. The task tool and an
// inserted workers row both answer with it, and the text about a started worker
// is rendered from it.
type StartOutcome struct {
	WorkerID  string `json:"worker_id"`
	Worker    string `json:"worker"`
	AgentType string `json:"agent_type"`
	ScopeMode string `json:"scope_mode"`
	// Outcome is workerStarted, or workerQueued while it waits for the workers
	// it follows.
	Outcome string `json:"outcome"`
	Round   int64  `json:"round"`
	JobID   string `json:"job_id"`
}

func startOutcome(start PreparedStart, round StartedRound) StartOutcome {
	outcome := workerStarted
	if len(start.Task.AfterWorkers) > 0 {
		outcome = workerQueued
	}
	return StartOutcome{
		WorkerID: round.WorkerID, Worker: round.Worker, AgentType: start.Task.AgentType,
		ScopeMode: string(start.Task.EffectiveScope().Mode), Outcome: outcome, Round: round.Round, JobID: start.Task.ID,
	}
}
