package orchestration

import (
	"context"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkflowRunLifecycle struct {
	Runs     WorkflowRuns
	Starts   WorkflowStarts
	Controls WorkflowControls
	Policy   WorkflowPolicy
	Topology WorkflowTopology
	// UnreadWaits is where a run says that its data cannot be read.
	UnreadWaits WorkflowUnreadWaits
}
type WorkflowRuns interface {
	Get(context.Context, string) (*api.WorkflowRun, error)
}
type WorkflowStarts interface {
	Start(context.Context, string, api.StartWorkflowRunRequest) (*api.WorkflowRun, error)
}
type WorkflowControls interface {
	Cancel(context.Context, string, string) (*api.WorkflowRun, error)
	Fail(context.Context, string, api.WorkflowFailure) (*api.WorkflowRun, error)
}
type WorkflowPolicy interface {
	AssertRunnable(context.Context, string) error
}
type WorkflowUnreadWaits interface {
	Follow(run runstate.RunRef) (release func())
	Begin(runID string, fact runstate.UnreadFact) (end func())
	Show(ctx context.Context, runID string)
}
type WorkflowTopology interface {
	RecordTopologyStages(context.Context, string, map[string]string, map[string][]string, string) error
	TryAutoAdvanceWithEntry(context.Context, string) (*api.WorkflowRun, int64, error)
}
