package worker

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

const reasonUnreadable = "unreadable merge inputs"

func (p promotePrimarySnapshot) version() checkpoint.FileVersion {
	return checkpoint.FileVersion{Exists: p.exists, Body: p.content}
}

// conflictOn describes why a file does not land, from the merge that found it.
func conflictOn(rel string, kind checkpoint.ConflictKind, hunks []checkpoint.MergeHunk, base, project, left checkpoint.FileVersion) PromoteConflict {
	out := PromoteConflict{
		Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved,
		Base: shownText(base), Primary: shownText(project), Branch: shownText(left),
	}
	line := func(text string) string { return strings.TrimRight(text, "\r\n") }
	for _, h := range hunks {
		out.Hunks = append(out.Hunks, api.WorkerMergeHunk{
			StartLine: h.StartLine, EndLine: h.EndLine, Base: line(h.Base), Primary: line(h.Target), Branch: line(h.Worker),
		})
	}
	switch {
	case kind == checkpoint.ConflictNotText:
		return artifactConflict(rel)
	case kind == checkpoint.ConflictEncodingChanged:
		out.Reason = api.WorkerPromoteReasonEncodingChanged
		out.Summary = []string{
			"on-disk encoding changed from " + textfile.Classify(project.Body).Encoding + " to " + textfile.Classify(left.Body).Encoding +
				" — choose the representation explicitly",
		}
		return out
	case kind == checkpoint.ConflictModifyDelete && !left.Exists:
		out.Reason = api.WorkerPromoteReasonBranchMissing
	}
	out.Summary = buildConflictSummary(out)
	return out
}

// shownText is a version's text, empty when it is none.
func shownText(version checkpoint.FileVersion) string {
	text, _, err := textfile.Decode(version.Body, textfile.LimitsForRaw(int64(len(version.Body))+1))
	if err != nil {
		return ""
	}
	return text
}

func truncateMergeText(s string) string {
	const max = 8000
	if len(s) <= max {
		return s
	}
	return runeclamp.CutBytes(s, max) + "\n" + runeclamp.Marker
}

func (s *MergeService) overlapJobsForPath(ctx context.Context, chat ChatResults, path string, skipJobID string) []string {
	tasks, err := s.openTasks(ctx, chat)
	if err != nil {
		slog.WarnContext(ctx, "list the results a file is shared with", "session_id", chat.SessionID, "error", err)
		return nil
	}
	path = filepath.ToSlash(strings.TrimSpace(path))
	var ids []string
	for _, task := range tasks {
		if task.ID == skipJobID {
			continue
		}
		files, err := s.openFiles(ctx, chat, &task)
		if err != nil {
			slog.WarnContext(ctx, "read what another result changes", "job_id", task.ID, "error", err)
			continue
		}
		if _, changes := slices.BinarySearch(files, path); changes {
			ids = append(ids, task.ID)
		}
	}
	return ids
}

// jobPromoteFiles lists the files a job's result changes. Only a result still in
// its workspace names folders, whose files it reads there.
func (s *MergeService) jobPromoteFiles(ctx context.Context, chat ChatResults, task *api.WorkerTask) ([]string, error) {
	roots := s.taskRootRefs(ctx, task)
	composed, err := s.resolveComposedResult(ctx, chat, task, roots, "")
	if err != nil || composed.hasCheckpoint {
		return composed.paths, err
	}
	return expandOverlayPromoteFiles(PromoteRootsForTask(task, roots), normalizeMergePaths(ctx, nil, *task, roots, ""))
}

func AssessPromotePaths3Way(ctx context.Context, svc *MergeService, chat ChatResults, task *api.WorkerTask, mergePaths []string) (PromoteAssessment, error) {
	if task == nil {
		return PromoteAssessment{}, nil
	}
	roots := []projectroot.RootRef(nil)
	if svc != nil {
		roots = svc.taskRootRefs(ctx, task)
	}
	promote := PromoteRootsForTask(task, roots)
	files, done, err := openWorkspaceFiles(ctx, promote, task)
	if err != nil {
		return PromoteAssessment{}, fmt.Errorf("worker %s has no valid workspace baseline: %w", task.ID, err)
	}
	defer done()
	out := PromoteAssessment{primary: make(map[string]promotePrimarySnapshot, len(mergePaths))}
	seen := map[string]struct{}{}
	for _, rel := range mergePaths {
		if _, again := seen[rel]; again {
			continue
		}
		seen[rel] = struct{}{}
		var overlaps []string
		if svc != nil {
			overlaps = svc.overlapJobsForPath(ctx, chat, rel, task.ID)
			out.OverlapJobIDs = idset.UnionSorted(out.OverlapJobIDs, overlaps)
		}
		conflict := func(c PromoteConflict) {
			c.OverlapJobIDs = overlaps
			out.Conflicts = append(out.Conflicts, c)
		}
		project, err := promote.projectSnapshot(task, rel)
		out.primary[rel] = project
		var merge checkpoint.FileMerge
		if err == nil {
			merge, err = files.land(ctx, rel, project.version())
		}
		if err != nil {
			slog.WarnContext(ctx, "read a file to merge it", "job_id", task.ID, "path", rel, "error", err)
			conflict(PromoteConflict{Path: rel, Reason: reasonUnreadable})
			continue
		}
		if merge.Conflict != "" {
			base, left, err := files.versions(ctx, rel)
			if err != nil {
				return PromoteAssessment{}, err
			}
			conflict(conflictOn(rel, merge.Conflict, merge.Hunks, base, project.version(), left))
			continue
		}
		// A file that landing leaves as it is stays visible, without a write.
		out.CleanPaths = append(out.CleanPaths, rel)
		switch {
		case merge.Result.Equal(project.version()):
		case !merge.Result.Exists:
			out.DeletedPaths = append(out.DeletedPaths, rel)
		default:
			out.MergeResults = append(out.MergeResults, PromoteMergeResult{Path: rel, Body: merge.Result.Body})
		}
	}
	enrichAssessmentPromoteOrders(ctx, svc, chat, task, &out)
	return out, nil
}

// projectSnapshot is the project's file now.
func (p PromoteRoots) projectSnapshot(task *api.WorkerTask, rel string) (promotePrimarySnapshot, error) {
	identity, err := p.locateIdentity(task, rel)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	content, exists, mode, err := readOptionalPromoteFile(identity.Primary)
	return promotePrimarySnapshot{content: content, exists: exists, mode: mode}, err
}

func artifactConflict(rel string) PromoteConflict {
	return PromoteConflict{
		Path:    rel,
		Reason:  api.WorkerPromoteReasonArtifact,
		Summary: []string{"binary or opaque content — host proposes keep_ours, keep_theirs, or drop"},
	}
}
