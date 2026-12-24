package worker

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

// refuseSharedTargets moves paths out of the clean ones when a linked folder makes them one file
// and their results differ.
func (assessment *PromoteAssessment) refuseSharedTargets(promote PromoteRoots, task *api.WorkerTask) error {
	plans, err := prepareMergeMutations(*assessment)
	if err != nil {
		return err
	}
	// A path that already holds the worker's result still states what its file must contain.
	planned := make(map[string]bool, len(plans))
	for _, plan := range plans {
		planned[plan.path] = true
	}
	for _, path := range assessment.CleanPaths {
		if held := assessment.primary[path]; !planned[path] && held.exists {
			plans = append(plans, promoteMutation{path: path, original: held.content, originalExists: true, originalMode: held.mode, target: held.content, targetExists: true})
		}
	}
	conflicts, err := sharedTargetConflicts(promote, task, nil, plans)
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

// resolvedSharedTargets reports the conflicts that resolutions leave or create among everything a
// promotion will write.
func resolvedSharedTargets(work promoteWork, assessment PromoteAssessment, plans promotePlans) ([]PromoteConflict, error) {
	promote := PromoteRootsForTask(work.task, work.roots)
	if assessment.checkpointPreview == nil {
		return sharedTargetConflicts(promote, work.task, nil, plans.all)
	}
	checkpointChanges := slices.DeleteFunc(slices.Clone(assessment.checkpointPreview.PlannedChanges), func(change checkpoint.PlannedChange) bool {
		return slices.Contains(plans.resolved, session.QualifyCheckpointPath(change.Path, work.roots))
	})
	return sharedTargetConflicts(promote, work.task, checkpointChanges, plans.direct)
}

// sharedTargetConflicts asks the promotion transaction which of these changes it would refuse.
func sharedTargetConflicts(promote PromoteRoots, task *api.WorkerTask, checkpointChanges []checkpoint.PlannedChange, plans []promoteMutation) ([]PromoteConflict, error) {
	roots, changes, err := promoteChanges(promote, task, plans)
	if err != nil {
		return nil, err
	}
	names := make(map[layeredfs.QualifiedPath]string, len(checkpointChanges)+len(changes))
	planned := make(map[string]promoteMutation, len(plans))
	for i, plan := range plans {
		names[changes[i].Path], planned[plan.path] = plan.path, plan
	}
	if len(checkpointChanges) > 0 {
		checkpointRoots, _, err := session.TargetRootsForTaskCheckpoint(task, promote.Roots, checkpoint.Manifest{})
		if err != nil {
			return nil, err
		}
		maps.Copy(roots, checkpointRoots)
		for _, change := range checkpointChanges {
			names[change.Path] = session.QualifyCheckpointPath(change.Path, promote.Roots)
		}
	}
	shared, err := checkpoint.FindSharedTargets(roots, append(slices.Clone(checkpointChanges), changes...))
	if err != nil {
		return nil, fmt.Errorf("find paths that share a file: %w", err)
	}
	var conflicts []PromoteConflict
	seen := map[string]bool{}
	for _, target := range shared {
		first, second := names[target.First], names[target.Second]
		for _, pair := range [][2]string{{first, second}, {second, first}} {
			if seen[pair[0]] {
				continue
			}
			seen[pair[0]] = true
			plan := planned[pair[0]]
			conflict := PromoteConflict{
				Path: pair[0], Reason: api.WorkerPromoteReasonSharedTarget, baseUnknown: true,
				Summary: []string{checkpoint.SharedTargetMessage(filepath.ToSlash(pair[1]))},
			}
			if max(len(plan.original), len(plan.target)) <= promoteConflictMaxFileBytes {
				conflict.Primary, conflict.Branch = string(plan.original), string(plan.target)
			}
			conflicts = append(conflicts, conflict)
		}
	}
	return conflicts, nil
}
