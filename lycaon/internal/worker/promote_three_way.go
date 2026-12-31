package worker

import (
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
	unread       bool
	conflict     PromoteConflict
	isConflict   bool
	merged       string
	encoding     string
	sourcePath   string
	sourceSHA256 string
	sourceSize   int64
	// noop keeps unchanged paths visible in the merge result.
	noop bool
	// isDelete distinguishes tombstones from absent create intents.
	isDelete bool
	primary  promotePrimarySnapshot
	live     *liveLanding
}

func unreadableMerge(rel string) promotePathVerdict {
	return promotePathVerdict{unread: true, isConflict: true, conflict: PromoteConflict{Path: rel, Reason: promoteReasonUnreadable, omitted: readyChoiceUnread}}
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
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(path)}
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
	if exceedsPromoteTextLimit(baseFile.Size) || exceedsPromoteTextLimit(project.size) || live != nil && exceedsPromoteTextLimit(live.worker.size) {
		return assessWholeFile(rel, baseFile, basePresent, project, live, branchBytes, branchPresent)
	}

	switch {
	case !branchPresent && !project.exists:
		return promotePathVerdict{noop: true}
	case !branchPresent:
		if basePresent && snapshotMatchesBaseline(baseFile, basePresent, project.content, project.exists, project.mode, project.exists) {
			return promotePathVerdict{isDelete: true}
		}
		primaryText, primaryTextOK := openPromoteText(project.content)
		if !primaryTextOK {
			return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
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
		var branchMode os.FileMode
		if live != nil {
			branchMode = live.worker.mode
		}
		if basePresent && snapshotMatchesBaseline(baseFile, basePresent, branchBytes, branchPresent, branchMode, live != nil && live.worker.exists) {
			return promotePathVerdict{noop: true}
		}
		branchText, branchTextOK := openPromoteText(branchBytes)
		if !branchTextOK {
			return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
		}
		if !basePresent {
			if _, err := textfile.EncodeBounded(branchText.content, branchText.encoding, textfile.LimitsForRaw(promoteConflictMaxFileBytes)); err != nil {
				return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
			}
			return promotePathVerdict{merged: branchText.content, encoding: branchText.encoding}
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

	primaryText, primaryTextOK := openPromoteText(project.content)
	if !primaryTextOK {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	branchText, branchTextOK := openPromoteText(branchBytes)
	if !branchTextOK {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	if len(project.content) > 0 && primaryText.encoding != branchText.encoding {
		return promotePathVerdict{isConflict: true, conflict: encodingConflict(rel, primaryText, branchText)}
	}
	verdict := assessPromotePathWithContent(ctx, primaryText.content, branchText.content, rel, baseline)
	if verdict.noop && live != nil && live.mode != project.mode {
		verdict.noop = false
		verdict.merged = branchText.content
	}
	if verdict.isConflict || verdict.noop || verdict.isDelete {
		return verdict
	}
	if _, err := textfile.EncodeBounded(verdict.merged, branchText.encoding, textfile.LimitsForRaw(promoteConflictMaxFileBytes)); err != nil {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	verdict.encoding = branchText.encoding
	return verdict
}

// When one side has no inline body, decide whole-file changes by digest.
// A missing body is never an empty file or a valid basis for a line merge.
func assessWholeFile(rel string, base workspacebaseline.File, basePresent bool, project promotePrimarySnapshot, live *liveLanding, branchBytes []byte, present bool) promotePathVerdict {
	worker := promotePrimarySnapshot{exists: present}
	if live != nil {
		worker = live.worker
	} else if present {
		worker.content, worker.size, worker.sha256 = branchBytes, int64(len(branchBytes)), contentSHA256(branchBytes)
	}
	unchanged := func(s promotePrimarySnapshot, modeKnown bool) bool {
		if !s.exists || !basePresent {
			return s.exists == basePresent
		}
		mode := os.FileMode(base.Mode)
		return mode.IsRegular() && (!modeKnown || mode.Perm() == s.mode) && s.sha256 != "" && s.sha256 == base.SHA256
	}
	equal := project.exists == worker.exists && project.sha256 == worker.sha256
	if equal && (live == nil || live.mode == project.mode) || unchanged(worker, live != nil) {
		return promotePathVerdict{noop: true}
	}
	if equal || unchanged(project, true) {
		if !worker.exists {
			return promotePathVerdict{isDelete: true}
		}
		if live != nil {
			return promotePathVerdict{sourcePath: live.workerPath, sourceSize: worker.size, sourceSHA256: worker.sha256}
		}
		if text, ok := openPromoteText(worker.content); ok {
			return promotePathVerdict{merged: text.content, encoding: text.encoding}
		}
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	conflict := PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved, baseUnknown: true, omitted: readyChoiceLarge}
	if !worker.exists {
		conflict.Reason = api.WorkerPromoteReasonBranchMissing
	}
	if text, ok := openPromoteText(project.content); ok {
		conflict.Primary = text.content
	}
	if text, ok := openPromoteText(worker.content); ok {
		conflict.Branch = text.content
	}
	return promotePathVerdict{isConflict: true, conflict: conflict}
}

func assessPromotePathWithContent(ctx context.Context, primary, branch, rel string, baseline *workspacebaseline.Reader) promotePathVerdict {
	rel = filepath.ToSlash(rel)
	if rel == "" {
		return promotePathVerdict{}
	}
	base, _, err := baseline.Content(ctx, rel)
	if err != nil {
		return unreadableMerge(rel)
	}
	if primary == branch {
		return promotePathVerdict{noop: true}
	}
	merged, sections, clean := checkpoint.MergeLines([]byte(base), []byte(primary), []byte(branch))
	if clean {
		return promotePathVerdict{merged: string(merged)}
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
			if verdict.conflict.omitted == readyChoiceUnread {
				if _, _, err := preserveProjectResolution(promote.PromoteRoots, task, rel, false); err != nil {
					verdict.conflict.omitted = readyChoiceUnavailable
				}
			}
			out.Conflicts = append(out.Conflicts, verdict.conflict)
			continue
		}
		if _, ok := seenClean[rel]; !ok {
			seenClean[rel] = struct{}{}
			out.CleanPaths = append(out.CleanPaths, rel)
			out.MergeResults = append(out.MergeResults, PromoteMergeResult{
				Path: rel, Content: verdict.merged, Encoding: verdict.encoding,
				SourcePath: verdict.sourcePath, SourceSHA256: verdict.sourceSHA256, SourceSize: verdict.sourceSize,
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

func artifactConflict(rel string) PromoteConflict {
	return PromoteConflict{
		Path:    rel,
		Reason:  api.WorkerPromoteReasonArtifact,
		omitted: readyChoiceOpaque,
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
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonArtifact, omitted: readyChoiceUnread}}
	}
	return unreadableMerge(rel)
}
