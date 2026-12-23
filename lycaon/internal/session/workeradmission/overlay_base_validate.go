package workeradmission

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// OverlayBaseRejection is the structured outcome of stacked-base validation
// at task() spawn. Code is empty when the base is valid (or unset for non-stacked).
type OverlayBaseRejection struct {
	Code string
	Data map[string]any
}

// ValidateStackedBase requires a finished, unlanded write overlay on the same parent session.
// An omitted base selects primary.
func ValidateStackedBase(
	ctx context.Context,
	list workeroutcomes.CycleLedger,
	parentSessionID, projectDir string,
	scope api.TaskScope,
) (OverlayBaseRejection, error) {
	base := strings.TrimSpace(scope.BaseOverlayID)
	if base == "" {
		return OverlayBaseRejection{}, nil
	}
	if list == nil {
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseMissing.String(),
			Data: map[string]any{"base_overlay_id": base},
		}, nil
	}
	// The base overlay's job ID equals its overlay ID; a valid base is a
	// non-terminal write overlay on this parent session.
	task, ok := list.Get(base)
	if !ok || task == nil {
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseMissing.String(),
			Data: map[string]any{"base_overlay_id": base},
		}, nil
	}
	if strings.TrimSpace(task.ParentSessionID) != strings.TrimSpace(parentSessionID) {
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseMissing.String(),
			Data: map[string]any{"base_overlay_id": base, "reason": "wrong_parent_session"},
		}, nil
	}
	if !task.EffectiveScope().IsWrite() {
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseMissing.String(),
			Data: map[string]any{"base_overlay_id": base, "reason": "base_is_read_scope"},
		}, nil
	}
	switch task.MergeStatus {
	case api.WorkerMergeStatusPending,
		api.WorkerMergeStatusApplying,
		api.WorkerMergeStatusRebasing:
		return OverlayBaseRejection{}, nil
	case "":
		// A running worker has only a changing tree; a child stacks on its finished result.
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseNotPending.String(),
			Data: map[string]any{"base_overlay_id": base, "merge_status": "running", "reason": "base_still_running"},
		}, nil
	case api.WorkerMergeStatusMerged:
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseNotPending.String(),
			Data: map[string]any{"base_overlay_id": base, "merge_status": string(task.MergeStatus), "reason": "already_promoted"},
		}, nil
	case api.WorkerMergeStatusOrphaned,
		api.WorkerMergeStatusRejected,
		api.WorkerMergeStatusAborted:
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseNotPending.String(),
			Data: map[string]any{"base_overlay_id": base, "merge_status": string(task.MergeStatus), "reason": "base_closed"},
		}, nil
	default:
		return OverlayBaseRejection{
			Code: policycode.OverlayBaseNotPending.String(),
			Data: map[string]any{"base_overlay_id": base, "merge_status": string(task.MergeStatus)},
		}, nil
	}
}
