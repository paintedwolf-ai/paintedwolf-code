package resultlanding

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

func mergeComplete(assessment PromoteAssessment) bool {
	return len(assessment.CleanPaths) == 0 && len(assessment.Conflicts) == 0
}

func remainingPromoteWork(assessment PromoteAssessment, applied []string) PromoteAssessment {
	done := map[string]struct{}{}
	for _, p := range applied {
		p = strings.TrimSpace(p)
		if p != "" {
			done[p] = struct{}{}
		}
	}
	mergeByPath := map[string]PromoteMergeResult{}
	for _, mr := range assessment.MergeResults {
		mergeByPath[mr.Path] = mr
	}
	deleted := map[string]struct{}{}
	for _, p := range assessment.DeletedPaths {
		deleted[p] = struct{}{}
	}
	var out PromoteAssessment
	for _, p := range assessment.CleanPaths {
		if _, ok := done[p]; !ok {
			out.CleanPaths = append(out.CleanPaths, p)
			if snapshot, ok := assessment.primary[p]; ok {
				if out.primary == nil {
					out.primary = make(map[string]promotePrimarySnapshot)
				}
				out.primary[p] = snapshot
			}
			if _, isDel := deleted[p]; isDel {
				out.DeletedPaths = append(out.DeletedPaths, p)
			}
			if mr, ok := mergeByPath[p]; ok {
				out.MergeResults = append(out.MergeResults, mr)
			}
		}
	}
	for _, c := range assessment.Conflicts {
		if _, ok := done[c.Path]; !ok {
			out.Conflicts = append(out.Conflicts, c)
		}
	}
	return out
}

// unlandedPromotePaths names what a promotion result still leaves to land.
func unlandedPromotePaths(out api.WorkerMergeResult) []string {
	paths := append([]string(nil), out.CleanPaths...)
	for _, conflict := range out.Conflicts {
		paths = append(paths, conflict.Path)
	}
	return paths
}

// composedPromoteResult is the single composed view of a checkpoint-backed
// result (folding any unlanded parent checkpoints) or legacy overlay paths,
// shared by preview, paths, change list, and drop closure.
type composedPromoteResult struct {
	hasCheckpoint bool
	manifest      checkpoint.Manifest
	paths         []string
	entries       []workercompletion.ChangedEntry
	// carried names the jobs whose changes the manifest includes besides its own.
	carried []string
}

func (r resultReader) resolveComposedResult(ctx context.Context, chat ChatResults, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) (composedPromoteResult, error) {
	if task == nil {
		return composedPromoteResult{}, nil
	}
	result, err := chat.openCheckpoint(task, roots, checkpointID)
	if err != nil {
		return composedPromoteResult{}, err
	}
	if !result.stored {
		paths, pErr := session.InspectOverlayChanges(ctx, task, roots, checkpointID)
		if pErr != nil {
			return composedPromoteResult{}, pErr
		}
		return composedPromoteResult{hasCheckpoint: false, paths: paths}, nil
	}
	changes, err := r.storedChanges(ctx, chat, task, result)
	if err != nil {
		return composedPromoteResult{}, err
	}
	return composedPromoteResult{
		hasCheckpoint: true,
		manifest:      changes.manifest,
		carried:       changes.carried,
		paths:         session.CheckpointManifestChangedPaths(changes.manifest, roots),
		entries:       session.CheckpointManifestChangedEntries(changes.manifest, roots),
	}, nil
}

func (r resultReader) jobPromotePaths(ctx context.Context, chat ChatResults, task *api.WorkerTask, checkpointID string) ([]string, error) {
	if task == nil {
		return nil, nil
	}
	roots := r.taskRootRefs(ctx, task)
	composed, err := r.resolveComposedResult(ctx, chat, task, roots, checkpointID)
	if err != nil {
		return nil, err
	}
	if composed.hasCheckpoint {
		return composed.paths, nil
	}
	return normalizeMergePaths(ctx, nil, *task, roots, checkpointID), nil
}

func unionPromotePaths(groups ...[]string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, group := range groups {
		for _, raw := range group {
			p := strings.TrimSpace(raw)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

func allowedPromotePathSet(task *api.WorkerTask, roots []projectroot.RootRef, allowedRoots []string) (map[string]struct{}, error) {
	if task == nil {
		return nil, nil
	}
	promote := PromoteRootsForTask(task, roots)
	allowed := make(map[string]struct{}, len(allowedRoots))
	for _, raw := range allowedRoots {
		rel := normalizeAllowedPromotePath(promote, raw)
		if rel != "" {
			allowed[rel] = struct{}{}
		}
	}
	return allowed, nil
}

func normalizeAllowedPromotePath(promote PromoteRoots, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(promote.Roots) <= 1 {
		rel := filepath.ToSlash(filepath.Clean(raw))
		rel = projectroot.BaselineDisplayPath(promote.Roots, promote.singleRootID(), rel)
		if rel == "" || rel == "." || sandbox.HasParentTraversal(rel) {
			return ""
		}
		return rel
	}
	root, scopeRel, ok := projectroot.ParseBaselinePath(promote.Roots, raw)
	if !ok || scopeRel == "" || scopeRel == "." {
		return ""
	}
	cleanSub := filepath.ToSlash(filepath.Clean(scopeRel))
	if cleanSub == "" || cleanSub == "." || sandbox.HasParentTraversal(cleanSub) {
		return ""
	}
	return projectroot.BaselineDisplayPath(promote.Roots, root.ID, cleanSub)
}

// validatePromotePaths keeps requested paths present in the overlay change set.
// A requested path naming a folder selects every changed entry below it by
// path-segment prefix, whether or not the folder itself is an entry.
func validatePromotePaths(task *api.WorkerTask, roots []projectroot.RootRef, allowedRoots []string, requested []string) (paths []string, err error) {
	if task == nil {
		return nil, nil
	}
	allowed, err := allowedPromotePathSet(task, roots, allowedRoots)
	if err != nil {
		return nil, err
	}
	for _, raw := range allowedRoots {
		if p := normalizeOverlayFilterPath(raw); p != "" {
			if allowed == nil {
				allowed = make(map[string]struct{}, len(allowedRoots))
			}
			allowed[p] = struct{}{}
		}
	}
	sortedAllowed := make([]string, 0, len(allowed))
	for p := range allowed {
		sortedAllowed = append(sortedAllowed, p)
	}
	sort.Strings(sortedAllowed)
	seen := map[string]struct{}{}
	add := func(p string) {
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	for _, raw := range requested {
		p := normalizeOverlayFilterPath(raw)
		if p == "" {
			continue
		}
		if _, ok := allowed[p]; ok {
			add(p)
		}
		prefix := p + "/"
		for _, candidate := range sortedAllowed {
			if strings.HasPrefix(candidate, prefix) {
				add(candidate)
			}
		}
	}
	return paths, nil
}

// validatePromoteResolutionPaths keeps resolutions for changed paths.
func validatePromoteResolutionPaths(task *api.WorkerTask, roots []projectroot.RootRef, allowedRoots []string, resolutions []api.WorkerPromoteResolution) (paths []string, err error) {
	if task == nil {
		return nil, nil
	}
	allowed, err := allowedPromotePathSet(task, roots, allowedRoots)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	for _, res := range resolutions {
		p := strings.TrimSpace(res.Path)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		if _, ok := allowed[p]; !ok {
			continue
		}
		paths = append(paths, p)
	}
	return paths, nil
}

const maxOverlayIntentSummaryRunes = 400

// EnrichOverlayIntent attaches a compact worker-intent block for preview_overlay.
func EnrichOverlayIntent(out *api.WorkerMergeResult, task *api.WorkerTask) {
	if out == nil || task == nil {
		return
	}
	intent := api.WorkerOverlayIntent{}
	if task.Result != nil {
		intent.Summary = truncateOverlayIntent(task.Result.Summary)
	}
	if task.Scope != nil {
		intent.ScopePaths = append([]string(nil), task.Scope.Normalized().Paths...)
	}
	if intent.Summary == "" {
		intent.Summary = truncateOverlayIntent(task.Brief)
	}
	if intent.Summary == "" && len(intent.ScopePaths) == 0 {
		return
	}
	out.OverlayIntent = &intent
}

func truncateOverlayIntent(s string) string {
	return runeclamp.Clamp(strings.TrimSpace(s), maxOverlayIntentSummaryRunes)
}

type promoteSyntaxIssue struct {
	path   string
	change syntaxhealth.Change
	// broken are the files that were found not to parse.
	broken                []string
	unhealthyInScopeCount int
	// unchecked are the file whose parse did not finish and those after it.
	unchecked []string
}

func validatePromoteSyntax(ctx context.Context, plans []promoteMutation, scopePaths []string) *promoteSyntaxIssue {
	return validatePromoteSyntaxWith(ctx, plans, scopePaths, syntaxhealth.EvaluateFinal)
}

func validatePromoteSyntaxWith(
	ctx context.Context,
	plans []promoteMutation,
	scopePaths []string,
	eval func(context.Context, string, []byte) syntaxhealth.Change,
) *promoteSyntaxIssue {
	changes := evaluateSideBySide(ctx, plans, eval)
	var issue *promoteSyntaxIssue
	seenUnhealthy := make(map[string]struct{})
	for i, plan := range plans {
		if !plan.targetExists {
			continue
		}
		change := changes[i]
		if change.Transition == syntaxhealth.TransitionAllowed {
			continue
		}
		// Any host parser failure, timeout, or cancellation prevents an
		// exhaustive syntax assessment; fail closed to that failure instead of
		// presenting partial syntax counts.
		if unfinished(change) {
			stopped := &promoteSyntaxIssue{path: plan.path, change: change}
			if issue != nil {
				stopped.broken, stopped.unhealthyInScopeCount = issue.broken, issue.unhealthyInScopeCount
			}
			for _, left := range plans[i:] {
				if left.targetExists {
					stopped.unchecked = append(stopped.unchecked, left.path)
				}
			}
			return stopped
		}
		if issue == nil {
			issue = &promoteSyntaxIssue{path: plan.path, change: change}
		}
		key := uniquePromotePlanKey(plan)
		if _, dup := seenUnhealthy[key]; dup {
			continue
		}
		seenUnhealthy[key] = struct{}{}
		issue.broken = append(issue.broken, plan.path)
		if pathInSuggestedScope(plan.path, scopePaths) {
			issue.unhealthyInScopeCount++
		}
	}
	return issue
}

// evaluateSideBySide parses the files that plans leave, as many at a time as the
// host gives processors to expensive work. It takes no further file once a parse
// did not finish, so every file before that one has its answer.
func evaluateSideBySide(ctx context.Context, plans []promoteMutation, eval func(context.Context, string, []byte) syntaxhealth.Change) []syntaxhealth.Change {
	changes := make([]syntaxhealth.Change, len(plans))
	var next atomic.Int64
	var stopped atomic.Bool
	var working sync.WaitGroup
	processors := backgroundwork.Process().Capacity()[string(backgroundwork.ResourceCPU)]
	for range min(int64(len(plans)), processors) {
		working.Go(func() {
			for !stopped.Load() {
				i := next.Add(1) - 1
				if i >= int64(len(plans)) {
					return
				}
				if !plans[i].targetExists {
					continue
				}
				if changes[i] = eval(ctx, plans[i].path, plans[i].target); unfinished(changes[i]) {
					stopped.Store(true)
				}
			}
		})
	}
	working.Wait()
	return changes
}

// unfinished reports a parse that says nothing about the file.
func unfinished(change syntaxhealth.Change) bool {
	return change.Transition != syntaxhealth.TransitionAllowed &&
		(change.Transition != syntaxhealth.TransitionFinalBroken || change.After.Failure != nil)
}

func uniquePromotePlanKey(plan promoteMutation) string {
	key := pathglob.NormalizeRel(plan.path)
	if key == "" {
		key = strings.TrimSpace(plan.path)
	}
	return plan.rootID + "\x00" + key
}

func pathInSuggestedScope(relPath string, scopePaths []string) bool {
	for _, pattern := range scopePaths {
		if pathglob.Covers(pattern, relPath) {
			return true
		}
	}
	return false
}

func (issue *promoteSyntaxIssue) rejectData(jobID string) map[string]any {
	data := issue.change.FeedbackFacts("merged")
	data["job_id"] = jobID
	data["path"] = issue.path
	if len(issue.unchecked) == 0 {
		data["unhealthy_count"] = len(issue.broken)
		data["unhealthy_in_scope_count"] = issue.unhealthyInScopeCount
	}
	return data
}

type promoteFileLock struct {
	file *os.File
}

func acquirePromoteFileLock(ctx context.Context, dataDir string) (*promoteFileLock, error) {
	path := filepath.Join(dataDir, "promote.lock")
	file, err := filelock.Open(path)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "worker.acquirePromoteFileLock", 10*time.Millisecond)
	defer tick.Stop()
	for {
		held, lockErr := filelock.TryExclusive(file)
		if lockErr != nil {
			_ = file.Close()
			return nil, lockErr
		}
		if held {
			return &promoteFileLock{file: file}, nil
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-ticker.C:
			tick.Wake()
		}
	}
}

func (l *promoteFileLock) release() {
	if l == nil || l.file == nil {
		return
	}
	_ = filelock.Unlock(l.file)
	_ = l.file.Close()
}

func projectConflictForSpill(c PromoteConflict) api.WorkerMergeConflict {
	return api.WorkerMergeConflict{
		Path:             c.Path,
		Reason:           c.Reason,
		Base:             c.Base,
		Primary:          c.Primary,
		Branch:           c.Branch,
		Summary:          append([]string(nil), c.Summary...),
		Hunks:            append([]api.WorkerMergeHunk(nil), c.Hunks...),
		OverlapWorkerIDs: append([]string(nil), c.OverlapJobIDs...),
		BranchDelta:      c.branchDelta(),
		BaseDelta:        c.baseDelta(),
		ConflictTier:     ClassifyConflictTier(c),
	}
}

func buildPromoteSpillResult(out api.WorkerMergeResult, assessment PromoteAssessment) api.WorkerMergeResult {
	spill := out
	spill.Conflicts = nil
	for _, c := range assessment.Conflicts {
		spill.Conflicts = append(spill.Conflicts, projectConflictForSpill(c))
	}
	return spill
}

// WritePromoteSpillWithCap persists a full overlay assessment with an optional byte cap override.
func WritePromoteSpillWithCap(hostDataDir, overlayID string, result api.WorkerMergeResult, maxSpillBytes int) (string, error) {
	hostDataDir = strings.TrimSpace(hostDataDir)
	overlayID = strings.TrimSpace(overlayID)
	if hostDataDir == "" || overlayID == "" {
		return "", nil
	}
	rel := tooloutput.PromoteSpillRelPath(overlayID)
	raw, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	if tooloutput.SpillFileTooLarge(len(raw), maxSpillBytes) {
		return "", fmt.Errorf("promote spill exceeds %d byte cap", tooloutput.EffectiveMaxSpillFileBytes(maxSpillBytes))
	}
	abs := filepath.Join(hostDataDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return "", err
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: hostDataDir, Rel: filepath.FromSlash(rel)},
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o750,
	}); err != nil {
		return "", err
	}
	return rel, nil
}

func (s *MergeService) attachPromoteSpill(hostDataDir, overlayID string, out *api.WorkerMergeResult, assessment PromoteAssessment) {
	if out == nil || len(assessment.Conflicts) == 0 {
		return
	}
	spillID := strings.TrimSpace(out.SpillID)
	if spillID == "" {
		spillID = nextPromoteSpillID(overlayID)
	}
	rel, err := WritePromoteSpillWithCap(hostDataDir, spillID, buildPromoteSpillResult(*out, assessment), out.SpillMaxBytes)
	if err != nil || rel == "" {
		return
	}
	out.SpillID = spillID
	out.SpillPath = rel
}
