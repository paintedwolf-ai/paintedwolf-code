package worker

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/pkg/api"
)

// refuseSharedTargets moves paths out of the clean ones when the project has one place for them and
// their results differ.
func (assessment *PromoteAssessment) refuseSharedTargets(promote PromoteRoots, task *api.WorkerTask) error {
	plans, err := prepareMergeMutations(*assessment)
	if err != nil {
		return err
	}
	// Non-live no-ops do not enter the transaction, but still claim their target.
	planned := make(map[string]bool, len(plans))
	for _, plan := range plans {
		planned[plan.path] = true
	}
	for _, path := range assessment.CleanPaths {
		if held := assessment.primary[path]; assessment.live[path] == nil && held.exists && !planned[path] {
			plans = append(plans, promoteMutation{path: path, noop: true, original: held.content, originalExists: true, originalMode: held.mode, originalSHA256: held.sha256, originalSize: held.size})
		}
	}
	conflicts, err := sharedTargetConflicts(promote, task, plans)
	if err != nil || len(conflicts) == 0 {
		return err
	}
	assessment.refuse(conflicts)
	return nil
}

// refuse takes conflicting paths out of the clean ones.
func (assessment *PromoteAssessment) refuse(conflicts []PromoteConflict) {
	refused := func(path string) bool {
		return slices.ContainsFunc(conflicts, func(conflict PromoteConflict) bool { return conflict.Path == path })
	}
	assessment.CleanPaths = slices.DeleteFunc(assessment.CleanPaths, refused)
	assessment.DeletedPaths = slices.DeleteFunc(assessment.DeletedPaths, refused)
	assessment.MergeResults = slices.DeleteFunc(assessment.MergeResults, func(result PromoteMergeResult) bool { return refused(result.Path) })
	assessment.Conflicts = append(assessment.Conflicts, conflicts...)
}

func sharedConflictPaths(conflicts []PromoteConflict) []string {
	var paths []string
	for _, conflict := range conflicts {
		if conflict.Reason == api.WorkerPromoteReasonSharedTarget {
			paths = append(paths, conflict.Path)
		}
	}
	return paths
}

// conflictsAfterResolutions reports what still stops a live landing once choices are made.
// Checkpoint landings evaluate all conflicts in their single preview with final choices.
func conflictsAfterResolutions(_ context.Context, work promoteWork, plans promotePlans) ([]PromoteConflict, error) {
	if work.checkpointID != "" {
		return nil, nil
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	return sharedTargetConflicts(promote, work.task, plans.all)
}

// addDroppedChoices records each dropped resolution as kept, even when the worker result does not
// name it, without overriding an existing choice on the same path.
func addDroppedChoices(choices map[string]checkpoint.ConflictResolution, resolutions []api.WorkerPromoteResolution) {
	for _, resolution := range resolutions {
		path := normalizeOverlayFilterPath(resolution.Path)
		if path == "" || resolution.Action != api.WorkerPromoteResolutionActionDrop {
			continue
		}
		if _, exists := choices[path]; !exists {
			choices[path] = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionKeepTarget}
		}
	}
}

// readPromotePrimary reads the project's side of a path.
func readPromotePrimary(promote PromoteRoots, task *api.WorkerTask, path string) promotePrimarySnapshot {
	identity, err := promote.locateIdentity(task, path)
	if err != nil {
		return promotePrimarySnapshot{unread: true}
	}
	snapshot, err := promote.observeProject(task, identity)
	snapshot.unread = err != nil
	return snapshot
}

// sharedTargetConflicts asks the promotion transaction which of these changes it would refuse.
func sharedTargetConflicts(promote PromoteRoots, task *api.WorkerTask, plans []promoteMutation) ([]PromoteConflict, error) {
	checked := make([]promoteMutation, 0, len(plans))
	for _, plan := range plans {
		if plan.noop {
			if (plan.live == nil || !plan.live.entryOnly) && plan.originalExists {
				plan.noop = false
				plan.target, plan.targetExists = plan.original, true
				plan.targetSHA256, plan.targetSize = plan.originalSHA256, plan.originalSize
				checked = append(checked, plan)
			}
			continue
		}
		checked = append(checked, plan)
	}
	roots, changes, err := promoteChanges(promote, task, checked)
	if err != nil {
		return nil, err
	}
	names := make(map[layeredfs.QualifiedPath]string, len(changes))
	planned := make(map[string]promoteMutation, len(checked))
	for i, plan := range checked {
		names[changes[i].Path], planned[plan.path] = plan.path, plan
	}
	shared, err := checkpoint.FindSharedTargets(roots, changes)
	if err != nil {
		return nil, fmt.Errorf("find paths that share a file: %w", err)
	}
	var conflicts []PromoteConflict
	seen := map[string]bool{}
	for _, target := range shared {
		first, second := names[target.First], names[target.Second]
		atFirst, atSecond := target.Messages(first, second)
		for _, side := range [][2]string{{first, atFirst}, {second, atSecond}} {
			if seen[side[0]] {
				continue
			}
			seen[side[0]] = true
			plan := planned[side[0]]
			conflict := PromoteConflict{Path: side[0], Reason: api.WorkerPromoteReasonSharedTarget, baseUnknown: true, Summary: []string{side[1]}}
			if max(len(plan.original), len(plan.target)) <= promoteConflictMaxFileBytes {
				conflict.Primary, conflict.Branch = string(plan.original), string(plan.target)
			}
			conflicts = append(conflicts, conflict)
		}
	}
	return conflicts, nil
}
