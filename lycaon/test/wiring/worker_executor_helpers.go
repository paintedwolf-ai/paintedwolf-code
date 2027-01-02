package wiring

import (
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/worker"
)

func WiringWorkerExecutor(h *Harness) *worker.LocalWorkerExecutor {
	exec := worker.NewLocalWorkerExecutor(h.Sessions.Manager.Workers, h.Workers.Queue, h.Sessions.Manager.Workspace, h.Sessions.Manager.Submissions, h.Sessions.Manager.Runner.Transcript, h.Sessions.Manager.Runner.Execution, h.Sessions.Manager.WorkerRecords, h.Sessions.Manager.Workers.Cancellations)
	exec.SetPromptInjects(prompts.NewInjectRenderer(
		prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}),
	))
	if h.Workflows.Manager != nil {
		exec.SetPhaseTouchPaths(h.Workflows.Manager.Ambient)
	}
	exec.Scratch = h.Sessions.Scratch
	exec.Waits = &awaitstore.Store{DB: h.DB}
	exec.SettlementRounds = h.Workers.Records
	return exec
}
