package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type promotePathVerdict struct {
	conflict   PromoteConflict
	isConflict bool
	merged     []byte
	// noop keeps unchanged paths visible in the merge result.
	noop bool
	// isDelete distinguishes tombstones from absent create intents.
	isDelete bool
	primary  promotePrimarySnapshot
}

// landed is the project's file once the path has landed.
func (v promotePathVerdict) landed() checkpoint.FileVersion {
	return checkpoint.FileVersion{Exists: !v.isDelete, Body: v.merged}
}

func baselineVersion(ctx context.Context, baseline *workspacebaseline.Reader, rel string) (checkpoint.FileVersion, error) {
	body, exists, err := baseline.Bytes(ctx, rel)
	return checkpoint.FileVersion{Exists: exists, Body: body}, err
}

func assessPromotePath3Way(ctx context.Context, promote PromoteRoots, task *api.WorkerTask, rel string, baseline *workspacebaseline.Reader) (out promotePathVerdict) {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" {
		return promotePathVerdict{}
	}
	identity, err := promote.locateIdentity(task, rel)
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: promoteReasonUnreadable}}
	}
	rel = projectroot.BaselineDisplayPath(promote.Roots, identity.RootID, identity.ScopeRel)
	primaryAbs, branchAbs := identity.Primary, identity.Branch
	primaryBytes, primaryExists, primaryMode, err := readOptionalPromoteFile(primaryAbs)
	if err != nil {
		return promotePathVerdict{
			isConflict: true,
			conflict:   PromoteConflict{Path: rel, Reason: promoteReasonUnreadable},
		}
	}
	out.primary = promotePrimarySnapshot{content: primaryBytes, exists: primaryExists, mode: primaryMode}
	defer func() {
		out.primary = promotePrimarySnapshot{content: primaryBytes, exists: primaryExists, mode: primaryMode}
	}()
	branchAvailable := session.OverlayWorkspaceAvailable(task)
	var branchBytes []byte
	branchPresent := false
	if branchAvailable {
		branchBytes, err = readPromoteFile(branchAbs)
		branchPresent = err == nil
		if err != nil && !os.IsNotExist(err) {
			return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: promoteReasonUnreadable}}
		}
	}
	if _, ok := openPromoteText(primaryBytes); !ok {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	if _, ok := openPromoteText(branchBytes); !ok {
		return promotePathVerdict{isConflict: true, conflict: artifactConflict(rel)}
	}
	base, err := baselineVersion(ctx, baseline, rel)
	if err != nil {
		return promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: "unreadable workspace baseline"}}
	}
	return assessPromoteVersions(rel, base,
		checkpoint.FileVersion{Exists: primaryExists, Body: primaryBytes},
		checkpoint.FileVersion{Exists: branchPresent, Body: branchBytes}, branchAvailable)
}

func assessPromoteVersions(rel string, base, project, left checkpoint.FileVersion, branchAvailable bool) promotePathVerdict {
	// A path without a change, or a workspace that is gone, asks for nothing.
	if left.Equal(base) || project.Equal(base) && !branchAvailable {
		return promotePathVerdict{noop: true}
	}
	merge := checkpoint.MergeFile(base, project, left)
	switch {
	case merge.Conflict != "":
		return promotePathVerdict{isConflict: true, conflict: versionsConflict(rel, merge, base, project, left)}
	case merge.Result.Equal(project):
		return promotePathVerdict{noop: true}
	case !merge.Result.Exists:
		return promotePathVerdict{isDelete: true}
	}
	return promotePathVerdict{merged: merge.Result.Body}
}

func versionsConflict(rel string, merge checkpoint.FileMerge, base, project, left checkpoint.FileVersion) PromoteConflict {
	conflict := PromoteConflict{
		Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved,
		Base: shownText(base.Body), Primary: shownText(project.Body), Branch: shownText(left.Body),
	}
	conflict.mergedAs(merge.Conflict, merge.Hunks, project.Body, left.Body)
	if !left.Exists {
		conflict.Reason = api.WorkerPromoteReasonBranchMissing
	}
	conflict.Summary = buildConflictSummary(conflict)
	return conflict
}

// mergedAs says what the merge of a file found: why it does not land, and the lines that conflict.
func (c *PromoteConflict) mergedAs(kind checkpoint.ConflictKind, hunks []checkpoint.MergeHunk, project, left []byte) {
	switch kind {
	case checkpoint.ConflictNotText:
		*c = artifactConflict(c.Path)
	case checkpoint.ConflictEncodingChanged:
		c.Reason = api.WorkerPromoteReasonEncodingChanged
		c.Summary = append(c.Summary, "on-disk encoding changed from "+encodingName(project)+" to "+encodingName(left)+
			" — choose the representation explicitly")
	default:
		c.Hunks = shownHunks(hunks)
	}
}

func encodingName(body []byte) string {
	if encoding := textfile.Classify(body).Encoding; encoding != "" {
		return encoding
	}
	return textfile.Unknown
}

// shownText is a version's text, or its bytes when the encoding is not known.
func shownText(body []byte) string {
	text, _, err := textfile.Decode(body, textfile.LimitsForRaw(int64(len(body))+1))
	if err != nil {
		return string(body)
	}
	return text
}

// shownHunks is where two versions conflict, or nothing when that is too much to show.
func shownHunks(hunks []checkpoint.MergeHunk) []api.WorkerMergeHunk {
	line := func(text string) string { return strings.TrimRight(text, "\r\n") }
	var out []api.WorkerMergeHunk
	size := 0
	for _, h := range hunks {
		if size += len(h.Base) + len(h.Target) + len(h.Worker); size > promoteConflictMaxFileBytes {
			return nil
		}
		out = append(out, api.WorkerMergeHunk{
			StartLine: h.StartLine, EndLine: h.EndLine, Base: line(h.Base), Primary: line(h.Target), Branch: line(h.Worker),
		})
	}
	return out
}

func truncateMergeText(s string) string {
	const max = 8000
	if len(s) <= max {
		return s
	}
	return runeclamp.CutBytes(s, max) + "\n" + runeclamp.Marker
}

func (s *MergeService) overlapJobsForPath(ctx context.Context, sessionID, path string, skipJobID string) []string {
	if s == nil || s.Sessions == nil {
		return nil
	}
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, sessionID)
	if err != nil {
		return nil
	}
	path = filepath.ToSlash(strings.TrimSpace(path))
	var ids []string
	for _, task := range tasks {
		if task.ID == skipJobID {
			continue
		}
		for _, root := range s.jobPromotePaths(ctx, &task, "") {
			promote := PromoteRootsForTask(&task, s.taskRootRefs(ctx, &task))
			files, err := expandOverlayPromoteFiles(promote, []string{root})
			if err != nil {
				continue
			}
			for _, f := range files {
				if f == path {
					ids = append(ids, task.ID)
					break
				}
			}
		}
	}
	return ids
}

func AssessPromotePaths3Way(ctx context.Context, svc *MergeService, sessionID string, task *api.WorkerTask, mergePaths []string) (PromoteAssessment, error) {
	if task == nil {
		return PromoteAssessment{}, nil
	}
	roots := []projectroot.RootRef(nil)
	if svc != nil {
		roots = svc.taskRootRefs(ctx, task)
	}
	promote := PromoteRootsForTask(task, roots)
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return PromoteAssessment{}, fmt.Errorf("worker %s has no valid workspace baseline: %w", task.ID, err)
	}
	defer func() { _ = baseline.Close() }()
	var out PromoteAssessment
	seenClean := map[string]struct{}{}
	recordSiblingOverlap := func(rel string) {
		if svc == nil {
			return
		}
		ids := svc.overlapJobsForPath(ctx, sessionID, rel, task.ID)
		out.OverlapJobIDs = idset.UnionSorted(out.OverlapJobIDs, ids)
	}
	for _, rel := range mergePaths {
		verdict := assessPromotePath3Way(ctx, promote, task, rel, baseline)
		if out.primary == nil {
			out.primary = make(map[string]promotePrimarySnapshot, len(mergePaths))
		}
		out.primary[rel] = verdict.primary
		if verdict.isDelete {
			// DeletedPaths drives primary removal.
			if _, ok := seenClean[rel]; !ok {
				seenClean[rel] = struct{}{}
				out.CleanPaths = append(out.CleanPaths, rel)
				out.DeletedPaths = append(out.DeletedPaths, rel)
				recordSiblingOverlap(rel)
			}
			continue
		}
		if verdict.noop {
			// Clean no-ops remain visible without a write.
			if _, ok := seenClean[rel]; !ok {
				seenClean[rel] = struct{}{}
				out.CleanPaths = append(out.CleanPaths, rel)
				recordSiblingOverlap(rel)
			}
			continue
		}
		if verdict.isConflict {
			conflict := verdict.conflict
			if svc != nil {
				conflict.OverlapJobIDs = svc.overlapJobsForPath(ctx, sessionID, rel, task.ID)
			}
			out.Conflicts = append(out.Conflicts, conflict)
			out.OverlapJobIDs = idset.UnionSorted(out.OverlapJobIDs, conflict.OverlapJobIDs)
			continue
		}
		if _, ok := seenClean[rel]; !ok {
			seenClean[rel] = struct{}{}
			out.CleanPaths = append(out.CleanPaths, rel)
			out.MergeResults = append(out.MergeResults, PromoteMergeResult{
				Path: rel, Body: verdict.merged,
			})
			recordSiblingOverlap(rel)
		}
	}
	if err := out.refuseSharedTargets(promote, task); err != nil {
		return PromoteAssessment{}, err
	}
	enrichAssessmentPromoteOrders(ctx, svc, sessionID, task, &out)
	return out, nil
}

func openPromoteText(raw []byte) (string, bool) {
	text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
	return text, err == nil
}

func artifactConflict(rel string) PromoteConflict {
	return PromoteConflict{
		Path:    rel,
		Reason:  api.WorkerPromoteReasonArtifact,
		Summary: []string{"binary or opaque content — host proposes keep_ours, keep_theirs, or drop"},
	}
}
