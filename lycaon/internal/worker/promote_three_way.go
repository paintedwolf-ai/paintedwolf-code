package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type promotePathVerdict struct {
	conflict   PromoteConflict
	isConflict bool
	// landed is the exact content that the project gets.
	landed checkpoint.Content
	// noop keeps unchanged paths visible in the merge result.
	noop bool
	// isDelete distinguishes tombstones from absent create intents.
	isDelete bool
	primary  promotePrimarySnapshot
	live     *liveLanding
}

// unreadableMerge names the version that was not read, or none when it is not known which.
func unreadableMerge(rel string, side conflictSide) promotePathVerdict {
	return promotePathVerdict{isConflict: true, conflict: PromoteConflict{
		Path: rel, Reason: api.WorkerPromoteReasonUnreadable, why: []conflictWhy{{Cause: CauseSideUnreadable, Side: side}},
	}}
}

// A live folder can arrive at an empty place or share an identical
// folder. Replacing a file or changing existing permissions needs review.
func assessLiveFolder(promote *PromoteResult, identity promoteIdentity, path string) promotePathVerdict {
	live, err := observeLiveEntry(promote.PromoteRoots, promote.task, identity)
	if err != nil {
		return promoteReadConflict(path, "", err)
	}
	project, worker := live.projectEntry, live.workerEntry
	var cause checkpoint.ConflictCause
	switch {
	case !worker.kind.IsDir() && project.exists && project.kind.IsDir():
		cause = CauseProjectFolderOnly
	case !worker.kind.IsDir():
		cause = CauseNotRegular
	case project.exists && !project.kind.IsDir():
		cause = checkpoint.CauseWorkerFolderOnly
	case project.exists && project.perm != worker.perm:
		cause = CauseFolderPermissions
	default:
		return promotePathVerdict{live: live, noop: project.exists}
	}
	return promotePathVerdict{isConflict: true, conflict: entryConflict(path, cause)}
}

func assessPromotePath3Way(ctx context.Context, promote *PromoteResult, rel string, baseline *workspacebaseline.Reader) (out promotePathVerdict) {
	rel = filepath.ToSlash(rel)
	if rel == "" {
		return promotePathVerdict{}
	}
	identity, err := promote.locateIdentity(promote.task, rel)
	if err != nil {
		slog.WarnContext(ctx, "path of a worker change has no place in the project", "path", rel, "err", err)
		verdict := unreadableMerge(rel, "")
		verdict.conflict.why = []conflictWhy{{Cause: CauseFolderUnknown}}
		return verdict
	}
	rel = projectroot.BaselineDisplayPath(promote.Roots, identity.RootID, identity.ScopeRel)
	project, err := promote.observeProject(promote.task, identity)
	if err != nil {
		if promote.Live() && errors.Is(err, errNotRegular) {
			return assessLiveFolder(promote, identity, rel)
		}
		return promoteReadConflict(rel, sideProject, err)
	}
	var live *liveLanding
	defer func() { out.primary = project; out.live = live }()
	var branch checkpoint.Content
	var branchPresent bool
	if promote.Live() {
		live, err = observeLiveLanding(ctx, promote.PromoteRoots, identity, project, baseline, rel, "")
		if err != nil {
			if errors.Is(err, errNotRegular) {
				out = assessLiveFolder(promote, identity, rel)
				live = out.live
				return out
			}
			return promoteReadConflict(rel, "", err)
		}
		branch, branchPresent = live.worker.content, live.worker.exists
	} else {
		branch, branchPresent, err = promote.PublishedContent(ctx, identity.RootID, identity.ScopeRel)
		if err != nil {
			return unreadableMerge(rel, sideWorker)
		}
	}
	out = assessFileContent(ctx, rel, baseline, project, live, branch, branchPresent)
	if live != nil && live.overlap {
		overlap := conflictWhy{Cause: checkpoint.CauseAttributesOverlap}
		if out.isConflict {
			out.conflict.why = append(out.conflict.why, overlap)
			return out
		}
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{
			Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved, why: []conflictWhy{overlap},
		}}
	}
	return out
}

func snapshotMatchesBaseline(base workspacebaseline.File, basePresent bool, content checkpoint.Content, mode os.FileMode, hasMode bool) bool {
	if !basePresent || !base.HasDigest() {
		return false
	}
	if hasMode && mode.Perm() != os.FileMode(base.Mode).Perm() {
		return false
	}
	return content.SHA256 == base.SHA256
}

func assessFileContent(ctx context.Context, rel string, baseline *workspacebaseline.Reader, project promotePrimarySnapshot, live *liveLanding, branch checkpoint.Content, branchPresent bool) promotePathVerdict {
	rel = filepath.ToSlash(rel)
	if rel == "" {
		return promotePathVerdict{}
	}
	baseFile, baseExisted, err := baseline.Lookup(ctx, rel)
	if err != nil {
		return unreadableMerge(rel, sideBase)
	}
	basePresent := baseExisted && !baseFile.Deleted

	switch {
	case !branchPresent && (!project.exists || !basePresent):
		return promotePathVerdict{noop: true}
	case !branchPresent:
		if snapshotMatchesBaseline(baseFile, basePresent, project.content, project.mode, true) {
			return promotePathVerdict{isDelete: true}
		}
		return conflictOf(PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonBranchMissing}, sinceBase(baseFile, checkpoint.CauseWorkerDeleted, sideWorker),
			recordedVersion(ctx, baseline, rel, baseFile, basePresent), versionOf(project.content), sideVersion{})
	case !project.exists:
		if !basePresent {
			return promotePathVerdict{landed: branch}
		}
		var branchMode os.FileMode
		if live != nil {
			branchMode = live.worker.mode
		}
		if snapshotMatchesBaseline(baseFile, basePresent, branch, branchMode, live != nil && live.worker.exists) {
			return promotePathVerdict{noop: true}
		}
		return conflictOf(PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved}, sinceBase(baseFile, checkpoint.CauseProjectDeleted, sideProject),
			recordedVersion(ctx, baseline, rel, baseFile, basePresent), sideVersion{}, versionOf(branch))
	}

	// Who changed the file decides. Only two different changes are merged, and
	// only they need text.
	modeChanges := live != nil && live.mode != project.mode
	switch {
	case project.content.SHA256 == branch.SHA256:
		if !modeChanges {
			return promotePathVerdict{noop: true}
		}
		return promotePathVerdict{landed: branch}
	case snapshotMatchesBaseline(baseFile, basePresent, project.content, 0, false),
		!basePresent && project.content.Empty():
		return promotePathVerdict{landed: branch}
	case snapshotMatchesBaseline(baseFile, basePresent, branch, 0, false):
		return promotePathVerdict{landed: project.content}
	}
	base := recordedVersion(ctx, baseline, rel, baseFile, basePresent)
	cause := checkpoint.CauseBothChanged
	var sections []checkpoint.ConflictSection
	if base.read && !project.content.Large && !branch.Large {
		var merged []byte
		merged, sections, cause = checkpoint.MergeVersions(base.body, project.content.Body, branch.Body)
		if cause == "" {
			return promotePathVerdict{landed: checkpoint.HeldContent(merged)}
		}
	}
	why := sinceBase(baseFile, cause, "")
	if !basePresent {
		why = conflictWhy{Cause: checkpoint.CauseBothAdded}
	}
	verdict := conflictOf(PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved}, why,
		base, versionOf(project.content), versionOf(branch))
	if verdict.conflict.Reason == api.WorkerPromoteReasonThreeWayUnresolved && verdict.conflict.Primary != "" {
		verdict.conflict.Hunks = conflictSectionsToHunks(sections)
	}
	return verdict
}

// recordedVersion is what the worker started from.
func recordedVersion(ctx context.Context, baseline *workspacebaseline.Reader, rel string, file workspacebaseline.File, present bool) sideVersion {
	switch {
	case !present:
		return sideVersion{read: true}
	case !os.FileMode(file.Mode).IsRegular():
		return sideVersion{}
	case !file.HasContent():
		return sideVersion{exists: true, dropped: true}
	}
	body, err := baseline.Body(ctx, rel, file)
	return sideVersion{body: body, exists: true, read: err == nil}
}

// sinceBase is the cause of a conflict over a file that was there at the start.
// When the baseline kept a digest without content, a delete/modify conflict
// already knows which side changed the file; base_too_large stays for two
// edits without a start body to merge, or for older baselines sealed without a
// digest.
func sinceBase(base workspacebaseline.File, cause checkpoint.ConflictCause, gone conflictSide) conflictWhy {
	if os.FileMode(base.Mode).IsRegular() && !base.HasContent() {
		if !base.HasDigest() || gone == "" {
			return conflictWhy{Cause: CauseBaseTooLarge, Side: gone}
		}
	}
	return conflictWhy{Cause: cause}
}

func conflictOf(conflict PromoteConflict, why conflictWhy, base, project, worker sideVersion) promotePathVerdict {
	conflict.why = []conflictWhy{why}
	conflict.baseUnknown = !base.exists && !base.read
	conflict.show(base, project, worker)
	return promotePathVerdict{isConflict: true, conflict: conflict}
}

func truncateMergeText(s string) string {
	const max = 8000
	if len(s) <= max {
		return s
	}
	return runeclamp.CutBytes(s, max) + "\n" + runeclamp.Marker
}

func AssessPromotePaths3Way(ctx context.Context, svc *MergeService, chat ChatResults, task *api.WorkerTask, mergePaths []string) (PromoteAssessment, error) {
	if task == nil {
		return PromoteAssessment{}, nil
	}
	roots := svc.taskRootRefs(ctx, task)
	promote, err := OpenPromoteResult(ctx, task, roots)
	if err != nil {
		return PromoteAssessment{}, err
	}
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return PromoteAssessment{}, fmt.Errorf("worker %s has no valid workspace baseline: %w", task.ID, err)
	}
	defer func() { _ = baseline.Close() }()
	var out PromoteAssessment
	seenClean := map[string]struct{}{}
	for _, rel := range mergePaths {
		verdict := assessPromotePath3Way(ctx, promote, rel, baseline)
		if out.primary == nil {
			out.primary = make(map[string]promotePrimarySnapshot, len(mergePaths))
			out.live = make(map[string]*liveLanding)
		}
		out.primary[rel] = verdict.primary
		out.live[rel] = verdict.live
		if verdict.isDelete {
			// DeletedPaths drives primary removal.
			if _, ok := seenClean[rel]; !ok {
				seenClean[rel] = struct{}{}
				out.CleanPaths = append(out.CleanPaths, rel)
				out.DeletedPaths = append(out.DeletedPaths, rel)
			}
			continue
		}
		if verdict.noop || verdict.live.createsDirectory() {
			// Neither an unchanged path nor a directory has merged bytes.
			if _, ok := seenClean[rel]; !ok {
				seenClean[rel] = struct{}{}
				out.CleanPaths = append(out.CleanPaths, rel)
			}
			continue
		}
		if verdict.isConflict {
			out.Conflicts = append(out.Conflicts, verdict.conflict)
			continue
		}
		if _, ok := seenClean[rel]; !ok {
			seenClean[rel] = struct{}{}
			out.CleanPaths = append(out.CleanPaths, rel)
			out.MergeResults = append(out.MergeResults, PromoteMergeResult{
				Path: rel, Content: verdict.landed,
			})
		}
	}
	if err := out.refuseSharedTargets(promote.PromoteRoots, task); err != nil {
		return PromoteAssessment{}, err
	}
	if err := assessOverlaps(svc, ctx, chat.SessionID, task, promote.PromoteRoots, &out, nil); err != nil {
		return PromoteAssessment{}, err
	}
	return out, nil
}

func entryConflict(rel string, cause checkpoint.ConflictCause) PromoteConflict {
	return PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonArtifact, entryOnly: true, why: []conflictWhy{{Cause: cause}}}
}

func promoteReadConflict(rel string, side conflictSide, err error) promotePathVerdict {
	if errors.Is(err, errNotRegular) {
		return promotePathVerdict{isConflict: true, conflict: entryConflict(rel, CauseNotRegular)}
	}
	return unreadableMerge(rel, side)
}
