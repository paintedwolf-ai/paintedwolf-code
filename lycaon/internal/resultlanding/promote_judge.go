package resultlanding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxJudgedFiles bounds the files of one result a plan merges.
var maxJudgedFiles = 10_000

// TooManyFilesError reports a result too large for a plan to judge.
type TooManyFilesError struct{ Files, Limit int }

func (e *TooManyFilesError) Error() string {
	return fmt.Sprintf("the result changes %d files, more than the %d that a plan judges", e.Files, e.Limit)
}

// Judge says how each of the jobs' results would merge now. It writes nothing,
// waits for no landing, rebuilds no branch and reads nothing but files.
func (s *MergeService) Judge(ctx context.Context, open promotionstate.Open, jobIDs []string) (map[string]overlayplan.Judged, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	r, chat := s.looking(open), openChat(open)
	out := make(map[string]overlayplan.Judged, len(jobIDs))
	for _, id := range jobIDs {
		task := open.Task(id)
		if task == nil {
			return nil, fmt.Errorf("job %s is not one of the chat", id)
		}
		judged := overlayplan.Judged{}
		judged.Judgement, judged.Err = r.judge(ctx, chat, task, s.reviews.get(id))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out[id] = judged
	}
	return out, nil
}

// Reviewed identifies the preview that a landing of the job is held to, or is empty.
func (s *MergeService) Reviewed(jobID string) string {
	review := s.reviews.get(jobID)
	if review == nil {
		return ""
	}
	identity := sha256.New()
	identify(identity, review.CheckpointID, checkpoint.Manifest{}, review)
	return hex.EncodeToString(identity.Sum(nil))
}

// looking reads results through what was read of the records before.
func (s *MergeService) looking(open promotionstate.Open) resultReader {
	r := s.reader()
	r.roots = func(_ context.Context, task *api.WorkerTask) []projectroot.RootRef { return open.Roots[task.ID] }
	return r
}

func openChat(open promotionstate.Open) ChatResults {
	return ChatResults{SessionID: open.SessionID, Lineage: open.Lineage, open: &openResults{
		judging: true, tasks: worker.AwaitingPromotion(open.Tasks, open.Shelved),
	}}
}

func (r resultReader) judge(ctx context.Context, chat ChatResults, task *api.WorkerTask, review *checkpoint.PromotionPreview) (overlayplan.Judgement, error) {
	work, done, err := r.openWork(ctx, chat, task, func(files []string) ([]string, error) {
		if len(files) > maxJudgedFiles {
			return nil, &TooManyFilesError{Files: len(files), Limit: maxJudgedFiles}
		}
		return files, nil
	})
	if tooMany := (*TooManyFilesError)(nil); errors.As(err, &tooMany) {
		return overlayplan.Judgement{Needs: overlayplan.ReasonTooManyFiles}, err
	}
	if err != nil {
		return overlayplan.Judgement{}, err
	}
	defer done()
	work.review = review
	merge, err := r.mergeToLand(ctx, work, nil)
	if err != nil {
		return overlayplan.Judgement{}, err
	}
	conflicts := conflictPaths(merge.assessment)
	verdict := decideLanding(ctx, conflicts, mergedWrites(merge.assessment), nil)
	files, order, err := r.order(ctx, chat, task, merge.assessment, verdict.files)
	if err != nil {
		return overlayplan.Judgement{}, err
	}
	out := overlayplan.Judgement{
		CleanPaths: merge.assessment.CleanPaths, ConflictPaths: conflicts, Needs: merge.needs,
		Order: order.Kind, After: order.After, Before: order.Before, Files: files,
	}
	if verdict.syntax != nil {
		out.BrokenPaths, out.UncheckedPaths = verdict.syntax.broken, verdict.syntax.unchecked
		out.CleanPaths = slices.DeleteFunc(slices.Clone(out.CleanPaths), func(path string) bool {
			return slices.Contains(out.BrokenPaths, path) || slices.Contains(out.UncheckedPaths, path)
		})
	}
	if (merge.needs == overlayplan.NeedsResolution || merge.needs == overlayplan.NeedsValidSyntax) && order.settles() {
		out.Needs = overlayplan.NeedsOthersFirst
	}
	return out, nil
}

func mergedWrites(assessment PromoteAssessment) (writes []promoteMutation) {
	for _, merged := range assessment.MergeResults {
		writes = append(writes, promoteMutation{path: merged.Path, target: merged.Body, targetExists: true})
	}
	return writes
}

// sharedFiles keeps the files that landing an open result outside kin may touch.
func (r resultReader) sharedFiles(ctx context.Context, chat ChatResults, files []string, kin []string) []string {
	var others [][]string
	for _, task := range chat.open.tasks {
		if slices.Contains(kin, task.ID) {
			continue
		}
		if changed, err := r.openFiles(ctx, chat, &task); err == nil {
			others = append(others, changed)
		}
	}
	return slices.DeleteFunc(slices.Clone(files), func(file string) bool {
		return !slices.ContainsFunc(others, func(changed []string) bool { return touches(changed, file) })
	})
}

// touches reports whether sorted files hold a path, one above it or one below it.
func touches(files []string, at string) bool {
	if below, _ := slices.BinarySearch(files, at+"/"); below < len(files) && strings.HasPrefix(files[below], at+"/") {
		return true
	}
	for ; at != "." && at != "/"; at = path.Dir(at) {
		if _, ok := slices.BinarySearch(files, at); ok {
			return true
		}
	}
	return false
}

// Allowed reports whether an open result of the chat conflicts on a project
// file, so that the coordinator may edit it to settle the conflict.
func (s *MergeService) Allowed(ctx context.Context, sessionID, rootDir, relPath string) (bool, error) {
	if s == nil || s.Sessions == nil {
		return false, nil
	}
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, strings.TrimSpace(sessionID))
	if err != nil || len(tasks) == 0 {
		return false, err
	}
	chat, err := s.readResults(ctx, &tasks[0])
	if err != nil {
		return false, err
	}
	chat.open = &openResults{judging: true, tasks: tasks}
	var unread error
	for _, task := range tasks {
		file, ok := projectFile(s.reader().taskRootRefs(ctx, &task), &task, rootDir, relPath)
		if !ok {
			continue
		}
		assessment, err := s.reader().assessFile(ctx, chat, &task, file)
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("read what job %s conflicts on: %w", task.ID, err))
			continue
		}
		if slices.Contains(conflictPaths(assessment), file) {
			return true, nil
		}
	}
	return false, unread
}

// projectFile spells a file under one of the project's roots as results do.
func projectFile(roots []projectroot.RootRef, task *api.WorkerTask, rootDir, rel string) (string, bool) {
	rel, rootDir = filepath.ToSlash(filepath.Clean(rel)), filepath.Clean(rootDir)
	for _, root := range roots {
		if filepath.Clean(root.Path) == rootDir {
			return projectroot.BaselineDisplayPath(roots, root.ID, rel), true
		}
	}
	return rel, len(roots) == 0 && filepath.Clean(task.WorkspacePath) == rootDir
}

func conflictPaths(assessment PromoteAssessment) []string {
	var out []string
	for _, conflict := range assessment.Conflicts {
		out = append(out, conflict.Path)
	}
	return out
}

// assessFile merges one file of an open result with the project as it is now.
func (r resultReader) assessFile(ctx context.Context, chat ChatResults, task *api.WorkerTask, file string) (PromoteAssessment, error) {
	work, done, err := r.openWork(ctx, chat, task, func(files []string) ([]string, error) {
		return slices.DeleteFunc(slices.Clone(files), func(at string) bool { return at != file }), nil
	})
	if err != nil {
		return PromoteAssessment{}, err
	}
	defer done()
	return r.assessPromoteOverlay(ctx, work, nil)
}

// openWork opens an open result with the files that among keeps, until done is called.
func (r resultReader) openWork(ctx context.Context, chat ChatResults, task *api.WorkerTask, among func(files []string) ([]string, error)) (work promoteWork, done func(), err error) {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return work, nil, fmt.Errorf("job %s has no workspace to read its result from", task.ID)
	}
	work = promoteWork{sessionID: chat.SessionID, overlayID: task.ID, chat: chat, task: task, roots: r.taskRootRefs(ctx, task)}
	result, err := chat.openCheckpoint(task, work.roots, "")
	if err != nil {
		return work, nil, err
	}
	work.checkpointID, done = result.manifest.CheckpointID, func() {}
	if !result.stored {
		lease, err := worker.LeaseExistingBranch(ctx, task, worker.BranchLeaseOptions{})
		if err != nil {
			return work, nil, err
		}
		done = lease.Release
	}
	files, err := r.openFiles(ctx, chat, task)
	if err == nil {
		work.paths, err = among(files)
	}
	if err != nil {
		done()
		return work, nil, err
	}
	return work, done, nil
}

// readFiles is what reading the files of a result gave.
type readFiles struct {
	files []string
	err   error
}

// openResults is the chat's results that have yet to land, with the files each
// changes, read once however often they are compared.
type openResults struct {
	// judging is for a look at several results: it previews only the files asked
	// about and opens each result once.
	judging bool
	opened  map[string]openedCheckpoint
	tasks   []api.WorkerTask
	files   map[string]readFiles
	// stacked holds the changes of results over those they build on.
	stacked  map[string]checkpoint.Manifest
	landings *landings
}

// openedCheckpoint is the checkpoint a job's result is stored in, if it is.
type openedCheckpoint struct {
	manifest checkpoint.Manifest
	contents checkpoint.Contents
	previews interface {
		Preview(ctx context.Context, req checkpoint.PreviewRequest) (*checkpoint.PromotionPreview, error)
		PreviewManifest(ctx context.Context, m checkpoint.Manifest, resolutions map[layeredfs.QualifiedPath]checkpoint.ConflictResolution) (*checkpoint.PromotionPreview, error)
	}
	stored bool
}

// checkpointOf names the checkpoint a job's result is stored in, or nothing.
func (c ChatResults) checkpointOf(task *api.WorkerTask) string {
	return session.TaskCheckpointID(task, c.CheckpointOf(task.ID))
}

// openCheckpoint verifies everything the checkpoint holds.
func (c ChatResults) openCheckpoint(task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) (openedCheckpoint, error) {
	judging := c.open != nil && c.open.judging
	if judging {
		if held, ok := c.open.opened[task.ID]; ok && (checkpointID == "" || checkpointID == held.manifest.CheckpointID) {
			return held, nil
		}
	}
	var opened openedCheckpoint
	if checkpointID == "" {
		if checkpointID = c.checkpointOf(task); checkpointID == "" {
			return opened, nil
		}
	}
	store, manifest, promoter, stored, err := session.NewTaskCheckpointPromoter(task, roots, checkpointID)
	opened = openedCheckpoint{manifest: manifest, contents: store, previews: promoter, stored: stored}
	if err == nil && judging {
		if c.open.opened == nil {
			c.open.opened = map[string]openedCheckpoint{}
		}
		c.open.opened[task.ID] = opened
	}
	return opened, err
}

// openFiles lists the files an open result changes, sorted.
func (r resultReader) openFiles(ctx context.Context, chat ChatResults, task *api.WorkerTask) ([]string, error) {
	if chat.open != nil {
		if held, ok := chat.open.files[task.ID]; ok {
			return held.files, held.err
		}
	}
	files, err := r.jobPromoteFiles(ctx, chat, task)
	files = slices.Sorted(slices.Values(files))
	if chat.open != nil {
		if chat.open.files == nil {
			chat.open.files = map[string]readFiles{}
		}
		chat.open.files[task.ID] = readFiles{files, err}
	}
	return files, err
}
