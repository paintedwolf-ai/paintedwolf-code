package worker

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

// refuseSharedTargets moves paths out of the clean ones when the project has one place for them and
// their results differ.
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
		if held := assessment.primary[path]; !planned[path] && held.exists && !held.mode.IsDir() {
			plans = append(plans, promoteMutation{path: path, original: held.content, originalExists: true, originalMode: held.mode, target: held.content, targetExists: true})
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

// conflictsAfterResolutions reports what still stops the landing once the choices are made, from the
// plan the landing follows.
func (s *MergeService) conflictsAfterResolutions(ctx context.Context, work promoteWork, plans *promotePlans) ([]PromoteConflict, error) {
	promote := PromoteRootsForTask(work.task, work.roots)
	if work.inspection.CheckpointID == "" {
		return sharedTargetConflicts(promote, work.task, plans.all)
	}
	if len(plans.choices) == 0 {
		return nil, nil
	}
	store, preview, err := s.previewWithChoices(ctx, work, plans.choices)
	if err != nil || preview == nil {
		return nil, err
	}
	plans.preview = preview
	var conflicts []PromoteConflict
	for _, conflict := range preview.Conflicts {
		path := session.QualifyCheckpointPath(conflict.Path, work.roots)
		conflicts = append(conflicts, convertCheckpointConflict(store, readPromotePrimary(promote, work.task, path), conflict, path))
	}
	return conflicts, nil
}

func (s *MergeService) previewWithChoices(ctx context.Context, work promoteWork, choices map[string]checkpoint.ConflictResolution) (*checkpoint.Store, *checkpoint.PromotionPreview, error) {
	store, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(work.task, work.roots, work.inspection.CheckpointID)
	if err != nil || !ok {
		return nil, nil, err
	}
	preview, err := taskCheckpointPreview(ctx, s, work.task, work.roots, manifest, promoter, choices)
	return store, preview, err
}

// addDroppedChoices records each dropped resolution as kept, even when the worker result does not
// name it, without overriding an existing choice on the same path.
func addDroppedChoices(choices map[string]checkpoint.ConflictResolution, resolutions []api.WorkerPromoteResolution) {
	for _, resolution := range resolutions {
		if resolution.Action == api.WorkerPromoteResolutionActionDrop {
			if _, exists := choices[resolution.Path]; !exists {
				choices[resolution.Path] = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionKeepTarget}
			}
		}
	}
}

// keptWithResolutions asks the preview which changes stay out because of what the resolutions keep,
// and states them as drops. It also returns all choices as a checkpoint takes them; expanded holds
// the resolutions with each dropped folder spelled out.
func (s *MergeService) keptWithResolutions(ctx context.Context, work promoteWork, resolutions, expanded []api.WorkerPromoteResolution, allowed map[string]struct{}) (map[string]checkpoint.ConflictResolution, []api.WorkerPromoteResolution, *checkpoint.PromotionPreview, error) {
	if work.inspection.CheckpointID == "" || len(resolutions) == 0 {
		return nil, nil, nil, nil
	}
	choices := map[string]checkpoint.ConflictResolution{}
	addDroppedChoices(choices, resolutions)
	for _, resolution := range expanded {
		path := strings.TrimSpace(resolution.Path)
		if _, changed := allowed[path]; !changed {
			continue
		}
		choice := checkpoint.ResolutionManualBytes
		switch api.WorkerPromoteResolutionAction(strings.TrimSpace(string(resolution.Action))) {
		case api.WorkerPromoteResolutionActionDrop, api.WorkerPromoteResolutionActionKeepOurs:
			choice = checkpoint.ResolutionKeepTarget
		case api.WorkerPromoteResolutionActionKeepTheirs:
			choice = checkpoint.ResolutionApplyWorker
		case api.WorkerPromoteResolutionActionKeepBoth:
		}
		choices[path] = checkpoint.ConflictResolution{Choice: choice}
	}
	_, preview, err := s.previewWithChoices(ctx, work, choices)
	if err != nil || preview == nil {
		return nil, nil, nil, err
	}
	var kept []api.WorkerPromoteResolution
	for _, change := range preview.Kept {
		path := session.QualifyCheckpointPath(change, work.roots)
		if _, changed := allowed[path]; changed {
			choices[path] = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionKeepTarget}
			kept = append(kept, api.WorkerPromoteResolution{Path: path, Action: api.WorkerPromoteResolutionActionDrop})
		}
	}
	return choices, kept, preview, nil
}

// readPromotePrimary reads the project's side of a path.
func readPromotePrimary(promote PromoteRoots, task *api.WorkerTask, path string) promotePrimarySnapshot {
	identity, err := promote.locateIdentity(task, path)
	if err != nil {
		return promotePrimarySnapshot{unread: true}
	}
	return readProjectEntry(promote, task, layeredfs.QualifiedPath{RootID: identity.RootID, Rel: identity.ScopeRel})
}

func readProjectEntry(promote PromoteRoots, task *api.WorkerTask, place layeredfs.QualifiedPath) promotePrimarySnapshot {
	dir := task.WorkspacePath
	if len(promote.Roots) > 1 {
		root, ok := projectroot.RootRefByID(promote.Roots, place.RootID)
		if !ok {
			return promotePrimarySnapshot{unread: true}
		}
		dir = root.Path
	}
	body, version, err := readPromotionEntry(dir, place.Rel, entryBody)
	return promotePrimarySnapshot{place: place, content: body, exists: version.exists, mode: version.mode, unread: err != nil}
}

func (a *PromoteAssessment) projectEntry(promote PromoteRoots, task *api.WorkerTask, id promoteIdentity) promotePrimarySnapshot {
	place := layeredfs.QualifiedPath{RootID: id.RootID, Rel: id.ScopeRel}
	if a.checkpointPreview != nil {
		var prior bool
		place, prior = a.checkpointPreview.ProjectEntry(place)
		if !prior {
			return promotePrimarySnapshot{place: place, fresh: true}
		}
	}
	return readProjectEntry(promote, task, place)
}

// sharedTargetConflicts asks the promotion transaction which of these changes it would refuse.
func sharedTargetConflicts(promote PromoteRoots, task *api.WorkerTask, plans []promoteMutation) ([]PromoteConflict, error) {
	roots, changes, err := promoteChanges(promote, task, plans)
	if err != nil {
		return nil, err
	}
	names := make(map[layeredfs.QualifiedPath]string, len(changes))
	planned := make(map[string]promoteMutation, len(plans))
	for i, plan := range plans {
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
