package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type promotePathVerdict struct {
	unread     bool
	conflict   PromoteConflict
	isConflict bool
	// landed is the exact content that the project gets.
	landed []byte
	// noop keeps unchanged paths visible in the merge result.
	noop bool
	// isDelete distinguishes tombstones from absent create intents.
	isDelete bool
	primary  promotePrimarySnapshot
	live     *liveLanding
}

func unreadableMerge(rel string) promotePathVerdict {
	return promotePathVerdict{unread: true, isConflict: true, conflict: PromoteConflict{Path: rel, Reason: promoteReasonUnreadable}}
}

// A live folder can arrive at an empty place or share an identical
// folder. Replacing a file or changing existing permissions needs review.
func assessLiveFolder(promote *PromoteResult, identity promoteIdentity, path string) promotePathVerdict {
	live, err := observeLiveEntry(promote.PromoteRoots, promote.task, identity)
	if err != nil {
		return promoteReadConflict(path, err)
	}
	project, worker := live.projectEntry, live.workerEntry
	if !worker.kind.IsDir() || project.exists && (!project.kind.IsDir() || project.perm != worker.perm) {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(path, "one side has a folder here and the other differs in kind or permissions — choose keep_ours, keep_theirs, or drop")}
	}
	return promotePathVerdict{live: live, noop: project.exists}
}

func assessPromotePath3Way(ctx context.Context, promote *PromoteResult, rel string, baseline *workspacebaseline.Reader) (out promotePathVerdict) {
	rel = filepath.ToSlash(rel)
	if rel == "" {
		return promotePathVerdict{}
	}
	identity, err := promote.locateIdentity(promote.task, rel)
	if err != nil {
		return unreadableMerge(rel)
	}
	rel = projectroot.BaselineDisplayPath(promote.Roots, identity.RootID, identity.ScopeRel)
	project, err := promote.observeProject(promote.task, identity)
	if err != nil {
		if promote.Live() && errors.Is(err, errNotRegular) {
			return assessLiveFolder(promote, identity, rel)
		}
		return promoteReadConflict(rel, err)
	}
	var live *liveLanding
	defer func() { out.primary = project; out.live = live }()
	var branchBytes []byte
	var branchPresent bool
	if promote.Live() {
		live, err = observeLiveLanding(ctx, promote.PromoteRoots, identity, project, baseline, rel, checkpoint.ResolutionApplyWorker)
		if err != nil {
			if errors.Is(err, errNotRegular) {
				out = assessLiveFolder(promote, identity, rel)
				live = out.live
				return out
			}
			return promoteReadConflict(rel, err)
		}
		if live.overlap {
			return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved}}
		}
		branchBytes, branchPresent = live.worker.content, live.worker.exists
	} else {
		branchBytes, branchPresent, err = promote.PublishedBytes(ctx, identity.RootID, identity.ScopeRel)
		if err != nil {
			return unreadableMerge(rel)
		}
	}
	return assessFileContent(ctx, rel, baseline, project, live, branchBytes, branchPresent)
}

func snapshotMatchesBaseline(base workspacebaseline.File, basePresent bool, raw []byte, present bool, mode os.FileMode, hasMode bool) bool {
	if !basePresent {
		return !present
	}
	if !present || base.Opaque || !os.FileMode(base.Mode).IsRegular() {
		return false
	}
	if hasMode && mode.Perm() != os.FileMode(base.Mode).Perm() {
		return false
	}
	return contentSHA256(raw) == base.SHA256
}

func assessFileContent(ctx context.Context, rel string, baseline *workspacebaseline.Reader, project promotePrimarySnapshot, live *liveLanding, branchBytes []byte, branchPresent bool) promotePathVerdict {
	rel = filepath.ToSlash(rel)
	if rel == "" {
		return promotePathVerdict{}
	}
	baseFile, baseExisted, err := baseline.Lookup(ctx, rel)
	if err != nil {
		return unreadableMerge(rel)
	}
	basePresent := baseExisted && !baseFile.Deleted

	switch {
	case !branchPresent && (!project.exists || !basePresent):
		return promotePathVerdict{noop: true}
	case !branchPresent:
		if snapshotMatchesBaseline(baseFile, basePresent, project.content, true, project.mode, true) {
			return promotePathVerdict{isDelete: true}
		}
		primaryText, primaryTextOK := openPromoteText(project.content)
		if !primaryTextOK {
			return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel, notMergeable(project.content, branchBytes))}
		}
		base, _, err := baseline.Content(ctx, rel)
		if err != nil {
			return unreadableMerge(rel)
		}
		return promotePathVerdict{
			isConflict: true,
			conflict: PromoteConflict{
				Path:    rel,
				Reason:  api.WorkerPromoteReasonBranchMissing,
				Base:    base,
				Primary: primaryText.content,
			},
		}
	case !project.exists:
		if !basePresent {
			return promotePathVerdict{landed: branchBytes}
		}
		var branchMode os.FileMode
		if live != nil {
			branchMode = live.worker.mode
		}
		if snapshotMatchesBaseline(baseFile, basePresent, branchBytes, true, branchMode, live != nil && live.worker.exists) {
			return promotePathVerdict{noop: true}
		}
		branchText, branchTextOK := openPromoteText(branchBytes)
		if !branchTextOK {
			return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel, notMergeable(project.content, branchBytes))}
		}
		base, _, err := baseline.Content(ctx, rel)
		if err != nil {
			return unreadableMerge(rel)
		}
		return promotePathVerdict{
			isConflict: true,
			conflict: PromoteConflict{
				Path:    rel,
				Reason:  api.WorkerPromoteReasonThreeWayUnresolved,
				Base:    base,
				Branch:  branchText.content,
				Summary: []string{"file deleted in project while modified by worker"},
			},
		}
	}

	// Who changed the file decides. Only two different changes are merged, and
	// only they need text.
	modeChanges := live != nil && live.mode != project.mode
	switch {
	case bytes.Equal(project.content, branchBytes):
		if !modeChanges {
			return promotePathVerdict{noop: true}
		}
		return promotePathVerdict{landed: branchBytes}
	case snapshotMatchesBaseline(baseFile, basePresent, project.content, true, 0, false),
		!basePresent && len(project.content) == 0:
		return promotePathVerdict{landed: branchBytes}
	case snapshotMatchesBaseline(baseFile, basePresent, branchBytes, true, 0, false):
		return promotePathVerdict{landed: project.content}
	}
	primaryText, primaryTextOK := openPromoteText(project.content)
	branchText, branchTextOK := openPromoteText(branchBytes)
	if !primaryTextOK || !branchTextOK {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel, notMergeable(project.content, branchBytes))}
	}
	if len(project.content) > 0 && primaryText.encoding != branchText.encoding {
		return promotePathVerdict{isConflict: true, conflict: encodingConflict(rel, primaryText, branchText)}
	}
	merged, verdict := mergePromoteText(ctx, primaryText.content, branchText.content, rel, baseline)
	if verdict.isConflict {
		return verdict
	}
	landed, err := textfile.EncodeBounded(merged, branchText.encoding, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel, "the merged text is over 2 MiB or has characters that the file's encoding cannot hold — choose keep_ours, keep_theirs, or drop")}
	}
	return promotePathVerdict{landed: landed}
}

// mergePromoteText merges two different changes of one text, or says how they
// conflict.
func mergePromoteText(ctx context.Context, primary, branch, rel string, baseline *workspacebaseline.Reader) (string, promotePathVerdict) {
	base, _, err := baseline.Content(ctx, rel)
	if err != nil {
		return "", unreadableMerge(rel)
	}
	merged, sections, clean := checkpoint.MergeLines([]byte(base), []byte(primary), []byte(branch))
	if clean {
		return string(merged), promotePathVerdict{}
	}
	conflict := PromoteConflict{
		Path:    rel,
		Reason:  api.WorkerPromoteReasonThreeWayUnresolved,
		Base:    base,
		Primary: primary,
		Branch:  branch,
		Hunks:   conflictSectionsToHunks(sections),
	}
	conflict.Summary = buildConflictSummary(conflict)
	return "", promotePathVerdict{isConflict: true, conflict: conflict}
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
				Path: rel, Content: string(verdict.landed),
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

type promoteText struct {
	content  string
	encoding string
}

func openPromoteText(raw []byte) (promoteText, bool) {
	doc, _, err := textfile.Open(raw, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
	if err != nil {
		return promoteText{}, false
	}
	return promoteText{content: doc.Text(), encoding: doc.Encoding()}, true
}

// notMergeable says why two versions of a file need a choice.
func notMergeable(versions ...[]byte) string {
	for _, version := range versions {
		if len(version) > promoteConflictMaxFileBytes {
			return "a version is over 2 MiB, too large to compare — choose keep_ours, keep_theirs, or drop"
		}
	}
	return "a version cannot be compared as text — choose keep_ours, keep_theirs, or drop"
}

func artifactConflict(rel, why string) PromoteConflict {
	return PromoteConflict{
		Path:    rel,
		Reason:  api.WorkerPromoteReasonArtifact,
		Summary: []string{why},
	}
}

func encodingConflict(rel string, primary, branch promoteText) PromoteConflict {
	return PromoteConflict{
		Path: rel, Reason: api.WorkerPromoteReasonEncodingChanged,
		Primary: primary.content, Branch: branch.content,
		Summary: []string{
			"on-disk encoding changed from " + primary.encoding + " to " + branch.encoding +
				" — choose the representation explicitly",
		},
	}
}

func promoteReadConflict(rel string, err error) promotePathVerdict {
	if errors.Is(err, errNotRegular) {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonArtifact}}
	}
	return unreadableMerge(rel)
}
