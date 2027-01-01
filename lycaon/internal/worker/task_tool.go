package worker

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// StartDeps is what a worker start runs on.
type StartDeps struct {
	Coordination     *workeradmission.Coordination
	Lanes            *WorkerLanes
	Queue            WorkerQueue
	Tasks            *TaskReads
	Agents           orchestration.AgentRegistry
	Workers          WorkersConfig
	ComposePrompt    ComposePrompt
	WebSearchEnabled func() bool
	Workflow         WorkflowTasks
	// WorkflowWork resolves dispatch constraints for an active workflow work id.
	WorkflowWork func(context.Context, string, string) (spawn.WorkflowWork, bool, error)
	// WorkerRecords records the worker each task starts and its first round.
	WorkerRecords *workerrecords.Store
	// Reviews binds a reviewer to the sealed result it reads.
	Reviews ReviewBinder
	// Plan resolves a task to its planned worker and gates its admission.
	Plan *workerplan.Service
	// HeadSHA records the workspace's Git base revision when an ad-hoc worker starts.
	HeadSHA workerplan.HeadSHAReader
}

// ComposePrompt renders a task's assignment. review is what a workflow review
// task reviews.
type ComposePrompt func(ctx context.Context, tctx tools.ToolContext, agentType string, brief api.WorkerTaskCharter, task *api.WorkerTask, review *reviewcoverage.Binding) (string, error)

// WorkflowTasks binds tasks to the session's workflow. Binding records nothing;
// a review is recorded in the transaction that adds its job.
type WorkflowTasks interface {
	BindWorkflowTask(ctx context.Context, tctx tools.ToolContext, workID string, task *api.WorkerTask) (*reviewcoverage.Reservation, error)
	RecordReviewTx(ctx context.Context, tx *sql.Tx, reservation reviewcoverage.Reservation) error
}

// ReviewBinder names a review's subject and accounts for it in the transaction
// that starts the review.
type ReviewBinder interface {
	Review(ctx context.Context, actor workerrecords.Actor, resultID string) (workerrecords.ReviewSubject, error)
	NoteReviewAccounted(sessionID, jobID string)
	stoppedWorkerReader
	// WorkerView reads a worker by its name.
	WorkerView(ctx context.Context, actor workerrecords.Actor, name string) (workerstate.View, error)
}

// IdentityResolver reads the same sources at admission and again at execution.
func (d StartDeps) IdentityResolver() workeradmission.TaskIdentityResolver {
	r := workeradmission.TaskIdentityResolver{WorkflowWork: d.resolveWorkflowWork}
	if d.WorkerRecords != nil && d.Tasks != nil {
		r.Result, r.ReadTask = d.WorkerRecords.Result, d.Tasks.ReadTask
	}
	return r
}

func (d StartDeps) resolveWorkflowWork(ctx context.Context, sessionID, workID string) (spawn.WorkflowWork, bool, error) {
	if d.WorkflowWork != nil {
		work, found, err := d.WorkflowWork(ctx, sessionID, workID)
		if err != nil || found {
			return work, found, err
		}
	}
	return d.Plan.ResolvePlannedWorkflowWork(ctx, sessionID, workID)
}

func taskIncludesLinkedCheckout(tctx tools.ToolContext, scope project.ProjectScope, task api.WorkerTask) bool {
	eff := task.EffectiveScope()
	if !eff.IsWrite() {
		return false
	}
	paths := eff.Paths
	if len(paths) == 0 {
		paths = task.Files
	}
	for _, root := range []string{scope.WorkspacePath, task.WorkspacePath, tctx.ActiveRootPath()} {
		if gitrepo.ScopeIncludesLinkedCheckout(root, paths) {
			return true
		}
	}
	for _, r := range tctx.Source.Roots {
		if gitrepo.ScopeIncludesLinkedCheckout(r.Path, paths) {
			return true
		}
	}
	return false
}
