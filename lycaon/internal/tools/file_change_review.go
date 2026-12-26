package tools

import (
	"context"
	"crypto/sha256"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// FileChangeTargetIndex is the file-change target naming a Git staging change.
const FileChangeTargetIndex = "index"

// FileChange binds a display preview to the resolved mutation paths.
type FileChange struct {
	// RecoveryLoss requires consent for a removal the host cannot undo.
	RecoveryLoss bool
	Preview      api.ApprovalFileChange
	Path         string
	FromPath     string
	// Kind says what happens to the files. Empty means the preview's content.
	Kind hitl.FileChangeKind
}

// Target states what the change does to one of its paths, exactly enough that
// another change of the same file is not mistaken for it.
func (c FileChange) Target(path string) hitl.NativePathTarget {
	kind := c.Kind
	switch {
	case c.Preview.Target == FileChangeTargetIndex:
		kind = hitl.FileStaging
	case kind == "":
		kind = hitl.FileContent
	}
	result := c.Preview.Operation + ":" + c.Preview.AfterSHA256 + ":" + c.Preview.PreviewNote
	if c.FromPath != "" {
		result += ":" + c.FromPath + ":" + c.Path
	}
	return hitl.NativePathTarget{Path: path, Write: true, Change: kind, Result: result, RecoveryLoss: c.RecoveryLoss}
}

// Matches reports whether c and other describe the exact same file change
// across paths, kind, operation, before/after hashes, preview note, and
// recovery-loss status.
func (c FileChange) Matches(other FileChange) bool {
	return c.Target(c.Path) == other.Target(other.Path) &&
		c.Target(c.FromPath) == other.Target(other.FromPath) &&
		c.Preview.BeforeSHA256 == other.Preview.BeforeSHA256
}

// FileChangeReviewer runs the ordinary approval gate with prepared file evidence.
type FileChangeReviewer func(context.Context, []FileChange) error

// FileChangeAsks reports whether a prepared change needs a person's answer. An
// error means the change is refused without asking.
type FileChangeAsks func(context.Context, FileChange) (bool, error)

type approvedFileChangesKey struct{}

// WithApprovedFileChanges marks changes already approved in a coupled upfront
// review so subsequent individual halves on the same context do not re-ask.
func WithApprovedFileChanges(ctx context.Context, changes ...FileChange) context.Context {
	if len(changes) == 0 {
		return ctx
	}
	existing, _ := ctx.Value(approvedFileChangesKey{}).([]FileChange)
	merged := make([]FileChange, 0, len(existing)+len(changes))
	merged = append(merged, existing...)
	merged = append(merged, changes...)
	return context.WithValue(ctx, approvedFileChangesKey{}, merged)
}

func filterApprovedFileChanges(ctx context.Context, changes []FileChange) []FileChange {
	approved, _ := ctx.Value(approvedFileChangesKey{}).([]FileChange)
	if len(approved) == 0 {
		return changes
	}
	var remaining []FileChange
	for _, change := range changes {
		matched := false
		for _, done := range approved {
			if change.Matches(done) {
				matched = true
				break
			}
		}
		if !matched {
			remaining = append(remaining, change)
		}
	}
	return remaining
}

// ReviewFileChanges authorizes prepared changes before they reach their destinations.
func (tc ToolContext) ReviewFileChanges(ctx context.Context, changes ...FileChange) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tc.checkChangeTargets(ctx, changes...); err != nil {
		return err
	}
	changes = filterApprovedFileChanges(ctx, changes)
	if len(changes) == 0 {
		return nil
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

func (tc ToolContext) checkChangeTargets(ctx context.Context, changes ...FileChange) error {
	var targets []agentpolicy.Target
	for _, change := range changes {
		for _, path := range []string{change.Path, change.FromPath} {
			targets = append(targets, agentpolicy.Target{Path: path, Mutation: true})
		}
	}
	return tc.CheckPolicyTargets(ctx, targets)
}

// AgentPolicyTarget classifies a change against this invocation's project roots.
func (tc ToolContext) AgentPolicyTarget(path string) (hitl.AgentPolicyTarget, bool) {
	return hitl.AgentPolicyTargetFor(path, HostWriteRoot(tc), ConfineRootsForAction(tc)...)
}

// contentReviews carries one invocation's content decisions. Keys hold the
// reviewed text with managed values echoed as references, the same text a
// native tool's preview carries, so review and gate hash to one key.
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
	if r.decided == nil {
		r.decided = make(map[contentReviewKey]string)
	}
	r.decided[contentReview(path, before, proposed)] = final
	r.cover(path, before, final)
}

func (r *contentReviews) cover(path, before, final string) {
	if r.covered == nil {
		r.covered = make(map[contentReviewKey]bool)
	}
	r.covered[contentReview(path, before, final)] = true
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
		if p.Target == FileChangeTargetIndex || change.FromPath != "" || p.PreviewNote != "" || (p.Operation != string(api.SourceChangeOpWrite) && p.Operation != string(api.SourceChangeOpCreate)) {
			return false
		}
		key := contentReview(change.Path, p.Before, p.After)
		if !r.covered[key] {
			return false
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
