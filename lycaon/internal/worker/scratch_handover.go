package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

var workerStartLog = observability.LazyComponent("worker_start")

// ScratchHandover gives a new worker its own copies of what the coordinator
// names in its scratch.
type ScratchHandover interface {
	StageHandover(ctx context.Context, giverSessionID, jobID string, entries []scratch.HandoverEntry) error
	DeliverHandover(ctx context.Context, jobID, receiverSessionID string, names []string) error
	DiscardHandover(jobID string) error
	SweepHandovers(ctx context.Context, unwanted func(ctx context.Context, jobID string) (bool, error)) error
}

// LoopReviewers says whether a task is a reviewer's in its workflow phase.
type LoopReviewers interface {
	ReviewsInLoop(ctx context.Context, task api.WorkerTask) (bool, error)
}

// SetScratchHandover lets a start name files and folders of the coordinator's
// scratch, except for the workers that reviewers names.
func (w *WorkerRows) SetScratchHandover(folders ScratchHandover, reviewers LoopReviewers) {
	w.starts.scratch, w.starts.reviewers = folders, reviewers
}

// handoverRefusal says why a named scratch path starts no worker. A copy that
// failed for any other reason has none.
type handoverRefusal string

const (
	handoverNotCopyable handoverRefusal = "not copyable"
	handoverMissing     handoverRefusal = "missing"
	handoverReview      handoverRefusal = "review"
	handoverNoSpace     handoverRefusal = "no space"
)

func refuseHandover(refusal handoverRefusal, named string) error {
	return &toolrejection.ToolReject{Code: policycode.WorkerScratchHandoverRefused, Data: map[string]any{
		"handover_not_copyable": refusal == handoverNotCopyable,
		"handover_missing":      refusal == handoverMissing,
		"handover_review":       refusal == handoverReview,
		"handover_no_space":     refusal == handoverNoSpace,
		"handover_path":         named,
	}}
}

// refuseHandoverClash refuses two paths whose copies would share one name. Some
// file systems do not tell upper from lower case.
func refuseHandoverClash(earlier, named string) error {
	return &toolrejection.ToolReject{Code: policycode.WorkerScratchHandoverRefused, Data: map[string]any{
		"handover_clashes_with": earlier, "handover_path": named,
	}}
}

// refuseHandoverCopy refuses copies that cannot be made, for the link that
// leads out of what was named, a full disk, or a cause it does not know.
func refuseHandoverCopy(named string, err error) error {
	var link *scratch.HandoverLinkError
	switch {
	case errors.As(err, &link):
		return &toolrejection.ToolReject{Code: policycode.WorkerScratchHandoverRefused, Data: map[string]any{
			"handover_link": workerScratchPrefix + link.Link, "handover_path": named,
		}}
	case pagedview.StorageFull(err):
		return refuseHandover(handoverNoSpace, named)
	default:
		return refuseHandover("", named)
	}
}

const workerScratchPrefix = "$" + projectroot.VirtualScratchLabel + "/"

// HandedOver lists what a job's worker received from the coordinator's scratch,
// by its name in the worker's own.
func HandedOver(files []string) []string {
	var names []string
	for _, file := range files {
		if name, ok := strings.CutPrefix(file, workerScratchPrefix); ok {
			names = append(names, name)
		}
	}
	return names
}

// selectHandover finds the coordinator's scratch paths among the files and
// context references of a start, and points both at the worker's copies.
func (s *WorkerStarts) selectHandover(ctx context.Context, tctx tools.ToolContext, charter *api.WorkerTaskCharter, p *PreparedStart) error {
	type placement struct{ source, named string }
	placed := map[string]placement{}
	rewrite := func(named []string) ([]string, error) {
		out := slices.Clone(named)
		for i, name := range named {
			entry, scratchPath, err := handoverEntry(ctx, tctx.Host.SessionScratchDir, name)
			if err != nil {
				return nil, err
			}
			if !scratchPath {
				continue
			}
			if p.Subject != nil || p.Review != nil {
				return nil, refuseHandover(handoverReview, name)
			}
			key := strings.ToLower(entry.Name)
			if earlier, taken := placed[key]; taken && earlier.source != entry.Source {
				return nil, refuseHandoverClash(earlier.named, name)
			} else if !taken {
				placed[key] = placement{source: entry.Source, named: name}
				p.Handover = append(p.Handover, entry)
			}
			out[i] = workerScratchPrefix + entry.Name
			if scope := p.Task.Scope; scope != nil {
				// A plan's files are also the focus of its worker.
				scope.Paths = slices.Clone(scope.Paths)
				for j := range scope.Paths {
					if scope.Paths[j] == name {
						scope.Paths[j] = out[i]
					}
				}
			}
		}
		return out, nil
	}
	var err error
	if p.Task.Files, err = rewrite(p.Task.Files); err != nil {
		return err
	}
	if charter.ContextRefs, err = rewrite(charter.ContextRefs); err != nil {
		return err
	}
	if charter.Supplement != nil {
		supplement := *charter.Supplement
		if supplement.ContextRefs, err = rewrite(supplement.ContextRefs); err != nil {
			return err
		}
		charter.Supplement = &supplement
	}
	placeScratchScope(tctx.Host.SessionScratchDir, p.Task.Scope)
	if len(p.Handover) == 0 {
		return nil
	}
	if s.reviewers != nil {
		reviews, err := s.reviewers.ReviewsInLoop(ctx, p.Task)
		if err != nil {
			return err
		}
		if reviews {
			return refuseHandover(handoverReview, workerScratchPrefix+p.Handover[0].Source)
		}
	}
	// The job lists every copy, so its worker starts with all of them or not at all.
	for _, entry := range p.Handover {
		if file := workerScratchPrefix + entry.Name; !slices.Contains(p.Task.Files, file) {
			p.Task.Files = append(p.Task.Files, file)
		}
	}
	return nil
}

// placeScratchScope names the coordinator's scratch paths in scope as paths of the
// worker's own scratch, the only one it can write.
func placeScratchScope(scratchDir string, scope *api.TaskScope) {
	if scope == nil {
		return
	}
	scope.Paths = slices.Clone(scope.Paths)
	for i, name := range scope.Paths {
		if rel, refusal, ok := scratchOperand(scratchDir, name); ok && refusal == "" {
			scope.Paths[i] = workerScratchPrefix + filepath.ToSlash(rel)
		}
	}
}

// handoverEntry resolves one named path. ok is false for a path that is not in
// a session folder, which keeps its meaning.
func handoverEntry(ctx context.Context, scratchDir, named string) (entry scratch.HandoverEntry, ok bool, err error) {
	rel, refusal, ok := scratchOperand(scratchDir, named)
	if !ok {
		return entry, false, nil
	}
	if refusal == "" {
		entry, refusal, err = inspectHandover(scratchDir, rel)
	}
	if err != nil {
		return entry, true, err
	}
	if refusal != "" {
		return entry, true, refuseHandover(refusal, named)
	}
	// The copy looks again: this answer comes before a person is asked.
	if err := scratch.CheckHandover(ctx, scratchDir, entry); err != nil {
		if ctx.Err() != nil {
			return entry, true, err
		}
		workerStartLog.Warn("inspect scratch files for a worker", "error", err)
		return entry, true, refuseHandoverCopy(named, err)
	}
	return entry, true, nil
}

func scratchOperand(scratchDir, named string) (rel string, refusal handoverRefusal, ok bool) {
	area, rel, addressed := projectroot.SessionAddress(named)
	switch {
	case addressed && area != projectroot.VirtualScratchLabel:
		return "", handoverNotCopyable, true
	case addressed:
		if scratchDir == "" {
			return "", handoverMissing, true
		}
		if _, err := projectroot.SessionPath(scratchDir, rel); err != nil {
			return "", handoverNotCopyable, true
		}
		return filepath.Clean(filepath.FromSlash(rel)), "", true
	case scratchDir == "" || !filepath.IsAbs(named):
		return "", "", false
	}
	// Below the folder of all scratch, only the coordinator's own counts.
	below, err := filepath.Rel(filepath.Dir(scratchDir), filepath.Clean(named))
	if err != nil || !filepath.IsLocal(below) {
		return "", "", false
	}
	rel, err = filepath.Rel(scratchDir, filepath.Clean(named))
	if err != nil || !filepath.IsLocal(rel) {
		return "", handoverNotCopyable, true
	}
	return rel, "", true
}

// inspectHandover follows links in the folders above an entry, never the entry
// itself, and refuses one that leads out of the scratch.
func inspectHandover(scratchDir, rel string) (scratch.HandoverEntry, handoverRefusal, error) {
	if rel == "." {
		return scratch.HandoverEntry{}, handoverNotCopyable, nil
	}
	base, err := filepath.EvalSymlinks(scratchDir)
	if err != nil {
		return missingHandover(err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Join(base, filepath.Dir(rel)))
	if err != nil {
		return missingHandover(err)
	}
	source, err := filepath.Rel(base, filepath.Join(parent, filepath.Base(rel)))
	if err != nil || !filepath.IsLocal(source) {
		return scratch.HandoverEntry{}, handoverNotCopyable, nil
	}
	source = filepath.ToSlash(source)
	// The worker has a temporary folder of its own.
	if top, _, _ := strings.Cut(source, "/"); top == enginepaths.ProgramTempDirName || path.Base(source) == enginepaths.ProgramTempDirName {
		return scratch.HandoverEntry{}, handoverNotCopyable, nil
	}
	info, err := os.Lstat(filepath.Join(base, filepath.FromSlash(source)))
	if err != nil {
		return missingHandover(err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return scratch.HandoverEntry{}, handoverNotCopyable, nil
	}
	return scratch.HandoverEntry{Name: path.Base(source), Source: source}, "", nil
}

func missingHandover(err error) (scratch.HandoverEntry, handoverRefusal, error) {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return scratch.HandoverEntry{}, handoverMissing, nil
	}
	return scratch.HandoverEntry{}, "", fmt.Errorf("inspect a scratch path for the worker: %w", err)
}

// stageHandover makes the copies of a start before its job exists. A refused
// start discards them.
func (s *WorkerStarts) stageHandover(ctx context.Context, p PreparedStart) error {
	if len(p.Handover) == 0 {
		return nil
	}
	if s.scratch == nil {
		return errors.New("session scratch is unavailable")
	}
	if s.deps.Tasks != nil {
		// A job that has no row yet is being started beside this one.
		err := s.scratch.SweepHandovers(ctx, func(ctx context.Context, jobID string) (bool, error) {
			task, found, err := s.deps.Tasks.ReadTask(ctx, jobID)
			return found && task.Status.IsTerminal(), err
		})
		if err != nil {
			workerStartLog.Warn("remove copies that no worker takes", "error", err)
		}
	}
	err := s.scratch.StageHandover(ctx, p.Task.ParentSessionID, p.Task.ID, p.Handover)
	if err == nil || ctx.Err() != nil {
		return err
	}
	workerStartLog.Warn("copy scratch files for a worker", "job_id", p.Task.ID, "error", err)
	return refuseHandoverCopy("", err)
}

func (s *WorkerStarts) discardHandover(p PreparedStart) {
	if len(p.Handover) == 0 || s.scratch == nil {
		return
	}
	if err := s.scratch.DiscardHandover(p.Task.ID); err != nil {
		workerStartLog.Warn("remove the copies of a start that was refused", "job_id", p.Task.ID, "error", err)
	}
}

// HandoverLeft reports that no job will take the copies staged for jobID. While
// no start is being made, that includes a job without a row.
func (r *TaskReads) HandoverLeft(ctx context.Context, jobID string) (bool, error) {
	task, found, err := r.ReadTask(ctx, jobID)
	return !found || task.Status.IsTerminal(), err
}

// deliverHandover completes the scratch of a worker before its job names the
// chat, so an interrupted start delivers again and no turn runs without it.
func (e *LocalWorkerExecutor) deliverHandover(ctx context.Context, task api.WorkerTask, childSessionID string) error {
	names := HandedOver(task.Files)
	if len(names) == 0 {
		return nil
	}
	if e.Scratch == nil {
		return &PermanentExecutionError{Err: errors.New("session scratch is unavailable")}
	}
	err := e.Scratch.DeliverHandover(ctx, task.ID, childSessionID, names)
	if errors.Is(err, scratch.ErrHandoverMissing) {
		return &PermanentExecutionError{Err: err}
	}
	return err
}
