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

// conflictSide is one version of a conflicting file: known when it was read or
// is known to be no file, unread when there is a file that could not be read,
// and neither for a link, a folder and a version nobody recorded.
type conflictSide struct {
	checkpoint.FileVersion
	known, unread bool
}

func (p promotePrimarySnapshot) version() checkpoint.FileVersion {
	return checkpoint.FileVersion{Exists: p.exists, Body: p.content}
}

// conflictOn describes why a file does not land, from the merge that found it.
func conflictOn(rel string, kind checkpoint.ConflictKind, hunks []checkpoint.MergeHunk, base, project, worker conflictSide) PromoteConflict {
	if kind == checkpoint.ConflictNotText {
		return artifactConflict(rel)
	}
	out := PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved, notFiles: !project.known || !worker.known}
	var unread, tooLarge []string
	for _, side := range []struct {
		name string
		conflictSide
	}{{"base", base}, {"project", project}, {"worker", worker}} {
		if side.unread {
			unread = append(unread, side.name)
		} else if len(side.Body) > promoteConflictMaxFileBytes {
			tooLarge = append(tooLarge, side.name)
		}
	}
	if len(tooLarge) > 0 {
		out.Reason, out.notes = api.WorkerPromoteReasonTooLarge, []string{"too large to show: " + strings.Join(tooLarge, ", ")}
	}
	if len(unread) > 0 {
		out.Reason, out.notes = api.WorkerPromoteReasonUnreadable, append(out.notes, "could not read: "+strings.Join(unread, ", "))
	}
	if len(out.notes) == 0 {
		out.Base, out.baseKnown = base.shown()
		out.Primary, out.projectKnown = project.shown()
		out.Branch, out.workerKnown = worker.shown()
		switch {
		case kind == checkpoint.ConflictEncodingChanged:
			out.Reason = api.WorkerPromoteReasonEncodingChanged
			out.notes = []string{
				"on-disk encoding changed from " + textfile.Classify(project.Body).Encoding + " to " + textfile.Classify(worker.Body).Encoding +
					" — choose the representation explicitly",
			}
		case kind == checkpoint.ConflictModifyDelete && worker.known && !worker.Exists:
			out.Reason = api.WorkerPromoteReasonBranchMissing
		}
	}
	if len(unread) == 0 {
		out.Hunks = shownHunks(hunks)
	}
	out.Summary = buildConflictSummary(out)
	return out
}

// shown is a version's text, and whether that is what the file holds.
func (s conflictSide) shown() (string, bool) {
	if !s.known {
		return "", false
	}
	text, _, err := textfile.Decode(s.Body, textfile.LimitsForRaw(int64(len(s.Body))+1))
	return text, err == nil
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

// overlapJobsForPath names the other open results that change a file, as far as
// their files can be read. unreadResults names the rest.
func (s *MergeService) overlapJobsForPath(ctx context.Context, chat ChatResults, path string, skipJobID string) ([]string, error) {
	tasks, err := s.openTasks(ctx, chat)
	if err != nil {
		return nil, fmt.Errorf("list the results a file is shared with: %w", err)
	}
	path = filepath.ToSlash(strings.TrimSpace(path))
	var ids []string
	for _, task := range tasks {
		if task.ID == skipJobID {
			continue
		}
		if files, err := s.openFiles(ctx, chat, &task); err == nil {
			if _, changes := slices.BinarySearch(files, path); changes {
				ids = append(ids, task.ID)
			}
		}
	}
	return ids, nil
}

// unreadResults names the open results whose files cannot be read. Each may
// change any file.
func (s *MergeService) unreadResults(ctx context.Context, chat ChatResults) ([]string, error) {
	tasks, err := s.openTasks(ctx, chat)
	if err != nil {
		return nil, fmt.Errorf("list the open results: %w", err)
	}
	var ids []string
	for _, task := range tasks {
		if _, err := s.openFiles(ctx, chat, &task); err != nil {
			slog.WarnContext(ctx, "read what another result changes", "job_id", task.ID, "error", err)
			ids = append(ids, task.ID)
		}
	}
	return ids, nil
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
			if overlaps, err = svc.overlapJobsForPath(ctx, chat, rel, task.ID); err != nil {
				return PromoteAssessment{}, err
			}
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
			conflict(PromoteConflict{Path: rel, Reason: api.WorkerPromoteReasonUnreadable, notFiles: true})
			continue
		}
		if merge.Conflict != "" {
			base, left, err := files.versions(ctx, rel)
			if err != nil {
				return PromoteAssessment{}, err
			}
			conflict(conflictOn(rel, merge.Conflict, merge.Hunks,
				conflictSide{base, true, false}, conflictSide{project.version(), true, false}, conflictSide{left, true, false}))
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
	return out, enrichAssessmentPromoteOrders(ctx, svc, chat, task, &out)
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
