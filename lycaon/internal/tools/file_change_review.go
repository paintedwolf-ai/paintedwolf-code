package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// FileChangeTargetIndex is the file-change target naming a Git staging change.
const FileChangeTargetIndex = "index"

// FileChange binds a display preview to the resolved mutation paths.
type FileChange struct {
	// RecoveryLoss requires consent for a removal the host cannot undo.
	RecoveryLoss bool
	// Removes marks a change that only takes an entry away.
	Removes bool
	// MakesFolder marks a change that only creates a folder.
	MakesFolder bool
	Preview     api.ApprovalFileChange
	Path        string
	FromPath    string
}

// FileChangeReviewer runs the ordinary approval gate with prepared file evidence.
type FileChangeReviewer func(context.Context, []FileChange) error

// ReviewFileChanges authorizes prepared changes before they reach their
// destinations. It is the only place that decides review and progress and that
// reserves a worker's files, so every write calls it, whoever owns the file. A
// review can wait for a person, so progress is checked again after it, and only
// an approved change reserves. A refusal is a *toolrejection.ChangeRefused.
func (tc ToolContext) ReviewFileChanges(ctx context.Context, changes ...FileChange) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	targets := tc.workerWriteTargets(changes)
	err := tc.checkWorkerScope(ctx, targets)
	if err == nil {
		err = tc.checkMutationProgress(ctx, changes)
	}
	if err == nil {
		err = tc.reviewFileChanges(ctx, changes)
	}
	if err == nil {
		err = tc.checkMutationProgress(ctx, changes)
	}
	if err == nil {
		err = tc.reserveWorkerFiles(ctx, targets)
	}
	if err == nil || ctx.Err() != nil {
		return err
	}
	return &toolrejection.ChangeRefused{Err: err}
}

// workerWriteTargets lists the files that a worker is about to change. Its
// scratch belongs to it alone and needs no reservation.
func (tc ToolContext) workerWriteTargets(changes []FileChange) []WorkerWriteTarget {
	if strings.TrimSpace(tc.Identity.WorkerJobID) == "" || tc.Source.WorkerCoord == nil {
		return nil
	}
	var targets []WorkerWriteTarget
	for _, change := range changes {
		if change.Preview.Target == FileChangeTargetIndex {
			continue
		}
		for _, path := range []string{change.Path, change.FromPath} {
			if path == "" {
				continue
			}
			root, rel, ok := tc.SourceLocation(path)
			if !ok && tc.InSessionScratch(path) {
				continue
			}
			target := WorkerWriteTarget{Path: path}
			if ok && rel != "" && rel != "." && !change.MakesFolder {
				target = WorkerWriteTarget{RootID: root.ID, Path: projectroot.DisplayPath(tc.Source.Roots, tc.Source.ActiveRootID, root.ID, rel)}
			}
			targets = append(targets, target)
		}
	}
	return targets
}

func (tc ToolContext) checkWorkerScope(ctx context.Context, targets []WorkerWriteTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return tc.Source.WorkerCoord.CheckWorkerScope(ctx, tc, targets[0].Path)
}

func (tc ToolContext) reserveWorkerFiles(ctx context.Context, targets []WorkerWriteTarget) error {
	if len(targets) == 0 {
		return nil
	}
	return tc.Source.WorkerCoord.BeforeWorkerWrite(ctx, tc, targets...)
}

func (tc ToolContext) checkMutationProgress(ctx context.Context, changes []FileChange) error {
	if tc.Effects.CheckMutationProgress == nil {
		return nil
	}
	for _, change := range changes {
		if change.Removes || change.Preview.RootID == "" || change.Preview.Target == FileChangeTargetIndex {
			continue
		}
		if err := tc.Effects.CheckMutationProgress(ctx, change.Preview.RootID, change.Path); err != nil {
			return err
		}
	}
	return nil
}

// ReviewRuledFiles asks once about the files in a folder that a path rule
// covers, before one change takes the folder as a whole. That change has its own
// review, which also reserves a worker's files.
func (tc ToolContext) ReviewRuledFiles(ctx context.Context, changes []FileChange) error {
	return tc.reviewFileChanges(ctx, changes)
}

func (tc ToolContext) reviewFileChanges(ctx context.Context, changes []FileChange) error {
	var targets []agentpolicy.Target
	for _, change := range changes {
		for _, path := range []string{change.Path, change.FromPath} {
			targets = append(targets, agentpolicy.Target{Path: path, Mutation: true})
		}
	}
	if err := tc.CheckPolicyTargets(ctx, targets); err != nil {
		return err
	}
	if tc.Files.FileChangeReview != nil {
		if err := tc.Files.FileChangeReview(ctx, changes); err != nil {
			return err
		}
		return ctx.Err()
	}
	for _, change := range changes {
		if change.RecoveryLoss {
			return &toolrejection.ToolReject{Code: policycode.SourceRecoveryApprovalUnavailable, Data: map[string]any{"path": change.Path}}
		}
		if change.Preview.Target == FileChangeTargetIndex {
			continue
		}
		for _, path := range []string{change.Path, change.FromPath} {
			if path == "" {
				continue
			}
			if _, policy := tc.AgentPolicyTarget(path); policy {
				return &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": path}}
			}
		}
	}
	return nil
}

// AgentPolicyTarget classifies a change against this invocation's project roots.
func (tc ToolContext) AgentPolicyTarget(path string) (hitl.AgentPolicyTarget, bool) {
	return hitl.AgentPolicyTargetFor(path, HostWriteRoot(tc), ConfineRootsForAction(tc)...)
}

// contentReviews carries one invocation's content decisions. Keys hold the
// reviewed text with managed values echoed as references, the same text a
// native tool's preview carries, so review and gate hash to one key. Content
// without a comparison is keyed by the hashes of its exact bytes.
type contentReviews struct {
	mu sync.Mutex
	// decided maps a reviewed proposal to the final bytes the person approved.
	decided map[contentReviewKey]string
	// covered holds approved final bytes the gate releases exactly once.
	covered map[contentReviewKey]bool
}

type contentReviewKey struct {
	path          string
	before, after [32]byte
}

func contentReview(path, before, after string) contentReviewKey {
	return contentReviewKey{fspath.CanonicalPath(path), sha256.Sum256([]byte(before)), sha256.Sum256([]byte(after))}
}

func uncomparedReview(path, beforeSHA256, afterSHA256 string) (contentReviewKey, bool) {
	key := contentReviewKey{path: fspath.CanonicalPath(path)}
	if n, err := hex.Decode(key.after[:], []byte(afterSHA256)); err != nil || n != len(key.after) {
		return contentReviewKey{}, false
	}
	if beforeSHA256 == "" {
		return key, true
	}
	n, err := hex.Decode(key.before[:], []byte(beforeSHA256))
	return key, err == nil && n == len(key.before)
}

// UncomparedDecision reports whether a person approved exactly these bytes in
// the invocation, and covers them at the gate again.
func (tc ToolContext) UncomparedDecision(path, beforeSHA256, afterSHA256 string) bool {
	r := tc.Files.contentReviews
	key, ok := uncomparedReview(path, beforeSHA256, afterSHA256)
	if r == nil || !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.decided[key]; !ok {
		return false
	}
	r.coverKey(key)
	return true
}

// RecordUncomparedApproval records the bytes a content checkpoint approved as a
// whole. The gate releases exactly those bytes once.
func (tc ToolContext) RecordUncomparedApproval(path, beforeSHA256, afterSHA256 string) {
	r := tc.Files.contentReviews
	key, ok := uncomparedReview(path, beforeSHA256, afterSHA256)
	if r == nil || !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decide(key, "")
	r.coverKey(key)
}

// ContentDecision returns the final bytes already approved for this exact
// proposal in the invocation and covers them at the gate again.
func (tc ToolContext) ContentDecision(path, before, proposed string) (string, bool) {
	r := tc.Files.contentReviews
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	final, ok := r.decided[contentReview(path, before, proposed)]
	if !ok {
		return "", false
	}
	r.cover(path, before, final)
	return final, true
}

// RecordContentApproval records the final bytes a content checkpoint approved
// for a proposal. The gate releases exactly those bytes once.
func (tc ToolContext) RecordContentApproval(path, before, proposed, final string) {
	r := tc.Files.contentReviews
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decide(contentReview(path, before, proposed), final)
	r.cover(path, before, final)
}

func (r *contentReviews) decide(key contentReviewKey, final string) {
	if r.decided == nil {
		r.decided = make(map[contentReviewKey]string)
	}
	r.decided[key] = final
}

func (r *contentReviews) cover(path, before, final string) {
	r.coverKey(contentReview(path, before, final))
}

func (r *contentReviews) coverKey(key contentReviewKey) {
	if r.covered == nil {
		r.covered = make(map[contentReviewKey]bool)
	}
	r.covered[key] = true
}

func (r *contentReviews) consume(changes []FileChange) bool {
	if r == nil || len(changes) == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]contentReviewKey, 0, len(changes))
	for _, change := range changes {
		p := change.Preview
		if p.Target == FileChangeTargetIndex || change.FromPath != "" || (p.Operation != string(api.SourceChangeOpWrite) && p.Operation != string(api.SourceChangeOpCreate)) {
			return false
		}
		// A preview with a note does not show the whole change, so only the
		// approval of its exact bytes covers it.
		key := contentReview(change.Path, p.Before, p.After)
		if p.PreviewNote != "" || !r.covered[key] {
			exact, ok := uncomparedReview(change.Path, p.BeforeSHA256, p.AfterSHA256)
			if !ok || !r.covered[exact] {
				return false
			}
			key = exact
		}
		keys = append(keys, key)
	}
	for _, key := range keys {
		delete(r.covered, key)
	}
	return true
}

// ConsumeContentApproval releases the exact bytes reviewed in this invocation once.
func (tc ToolContext) ConsumeContentApproval(changes []FileChange) bool {
	return tc.Files.contentReviews.consume(changes)
}
