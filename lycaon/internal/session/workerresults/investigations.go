package workerresults

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// InvestigationReview originates at parent review, never worker-supplied
// message content. The root keys and generations pin exactly what was shown.
type InvestigationReview struct {
	JobID, ChildSessionID, ResultHandle string
	Attempt                             int
	Table, As, ParentKey, ChildKey      string
	ParentGeneration, ChildGeneration   int64
}

// SetInvestigations wires reviewed investigation transfers.
func (m *Cards) SetInvestigations(assignments InvestigationAssignments) {
	m.investigations = assignments
}

// InvestigationAssignments publishes and lists parent-reviewed transfers.
// Assignment and result identity are verified against durable worker state.
type InvestigationAssignments interface {
	InvestigationTasks(context.Context, string, string) ([]api.WorkerTask, error)
	TransferInvestigation(context.Context, api.WorkerTask, string, shell.Invocation, shell.Invocation, workspace.Assignment) (shell.Result, error)
}

// AdoptInvestigation is create-only. Supply As for a changed fork to keep the
// existing parent table untouched. Re-review after either generation changes.
func (m *Cards) AdoptInvestigation(ctx context.Context, parentID string, r InvestigationReview, parent, child shell.Invocation) (shell.Result, error) {
	if r.ResultHandle == "" {
		return shell.Result{Status: 1}, workspace.ErrUnavailable
	}
	return m.transferInvestigation(ctx, parentID, r, parent, child)
}

// ForkInvestigation selects one committed table for private worker use.
func (m *Cards) ForkInvestigation(ctx context.Context, parentID string, r InvestigationReview, parent, child shell.Invocation) (shell.Result, error) {
	if r.ResultHandle != "" {
		return shell.Result{Status: 1}, workspace.ErrUnavailable
	}
	return m.transferInvestigation(ctx, parentID, r, parent, child)
}

func (m *Cards) transferInvestigation(ctx context.Context, parentID string, r InvestigationReview, parent, child shell.Invocation) (shell.Result, error) {
	denied := shell.Result{Status: 1}
	if m == nil || parentID == "" || r.JobID == "" || r.ChildSessionID == "" || r.Attempt <= 0 {
		return denied, workspace.ErrUnavailable
	}
	if m.tasks == nil || m.investigations == nil {
		return denied, workspace.ErrUnavailable
	}
	task, ok, err := m.tasks.ReadTask(ctx, r.JobID)
	if err != nil {
		return denied, workspace.Unreadable(fmt.Errorf("read worker job %s for its investigation: %w", r.JobID, err))
	}
	if !ok || task == nil || task.ParentSessionID != parentID || task.ChildSessionID != r.ChildSessionID || task.Attempt != r.Attempt {
		return denied, workspace.ErrStale
	}
	a := workspace.Assignment{From: r.ParentKey, To: r.ChildKey, Input: r.ParentGeneration, Output: r.ChildGeneration, Table: r.Table, As: r.As}
	if r.ResultHandle != "" {
		a.From, a.To = a.To, a.From
		a.Input, a.Output = a.Output, a.Input
		parent, child = child, parent
	}
	return m.investigations.TransferInvestigation(ctx, *task, r.ResultHandle, parent, child, a)
}

// InvestigationTasks lists only concrete active or successfully settled
// assignments. Retired attempts and text-only worker names cannot be used.
func (m *Cards) InvestigationTasks(ctx context.Context, project, parent string) ([]api.WorkerTask, error) {
	if m == nil || project == "" || parent == "" {
		return nil, workspace.ErrUnavailable
	}
	if m.investigations == nil {
		return nil, workspace.ErrUnavailable
	}
	return m.investigations.InvestigationTasks(ctx, project, parent)
}
