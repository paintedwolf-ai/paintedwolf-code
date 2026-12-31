package workeradmission

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func (r TaskIdentityResolver) stackedBase(ctx context.Context, sessionID, handle string) (*api.WorkerTask, error) {
	if handle == "" {
		return nil, nil
	}
	if r.Result == nil || r.ReadTask == nil {
		return nil, fmt.Errorf("stacked task readers unavailable")
	}
	sessionID = strings.TrimSpace(sessionID)
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	ref, err := r.Result(ctx, actor, handle)
	if errors.Is(err, workerrecords.ErrResultNotFound) {
		return nil, &toolrejection.ToolReject{Code: policycode.ResultHandleUnknown, Data: map[string]any{"tool": "task", "overlay_id": handle}}
	}
	if err != nil {
		return nil, err
	}
	job, found, err := r.ReadTask(ctx, ref.JobID)
	if err != nil || !found {
		return nil, err
	}
	if job == nil || job.ID == "" || job.ID != ref.JobID || ref.ResultID != handle || job.ResultHandle != handle {
		return nil, fmt.Errorf("inconsistent worker result owner")
	}
	return job, nil
}

// JobScope checks the resolved base before producing a scope for the queue.
// The submitted scope keeps the result handle for guard facts and rejections.
func (id TaskIdentity) JobScope(parentSessionID string) (api.TaskScope, *toolrejection.ToolReject) {
	scope := id.Scope
	if scope.BaseOverlayID == "" {
		return scope, nil
	}
	if !scope.IsWrite() {
		return api.TaskScope{}, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{
				"tool": "task", "field": "scope.base_overlay_id",
				"reason": "base_overlay_requires_write_scope", "read_worker_with_base": true,
			},
		}
	}
	job := id.base
	data := map[string]any{"base_overlay_id": scope.BaseOverlayID}
	code := policycode.OverlayBaseMissing
	switch {
	case job == nil:
	case strings.TrimSpace(job.ParentSessionID) != strings.TrimSpace(parentSessionID):
		data["reason"] = "wrong_parent_session"
	case !job.EffectiveScope().IsWrite():
		data["reason"] = "base_is_read_scope"
	case workerstate.CanBuildOn(job):
		scope.BaseOverlayID = job.ID
		return scope, nil
	default:
		code = policycode.OverlayBaseNotPending
		data["merge_status"] = string(job.MergeStatus)
		switch {
		case job.MergeStatus == "":
			data["merge_status"], data["reason"] = "running", "base_still_running"
		case job.MergeStatus == api.WorkerMergeStatusMerged:
			data["reason"] = "already_promoted"
		case job.MergeStatus.IsUnlanded(), job.ResultDisposition == api.WorkerResultShelved:
			data["reason"] = "base_closed"
		}
	}
	return api.TaskScope{}, &toolrejection.ToolReject{Code: code, Data: data}
}

// CheckPreparedBase verifies that the same job still backs the approved
// result. Call it in the transaction that inserts the child.
func (r TaskIdentityResolver) CheckPreparedBase(ctx context.Context, sessionID, handle string, prepared api.TaskScope) error {
	id := TaskIdentity{Scope: prepared}
	id.Scope.BaseOverlayID = handle
	base, err := r.stackedBase(ctx, sessionID, handle)
	if err != nil {
		return err
	}
	id.base = base
	scope, reject := id.JobScope(sessionID)
	if reject != nil {
		return reject
	}
	if scope.BaseOverlayID != prepared.BaseOverlayID {
		return fmt.Errorf("prepared worker base changed")
	}
	return nil
}
