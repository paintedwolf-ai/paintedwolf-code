package tools

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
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

// FileChangeReviewer runs the ordinary approval gate with prepared file evidence.
type FileChangeReviewer func(context.Context, []FileChange) error

// FileChangeAsks reports whether a prepared change needs a person's answer. An
// error means the change is refused without asking.
type FileChangeAsks func(context.Context, FileChange) (bool, error)

// ReviewFileChanges authorizes prepared changes before they reach their destinations.
func (tc ToolContext) ReviewFileChanges(ctx context.Context, changes ...FileChange) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tc.checkChangeTargets(ctx, changes...); err != nil {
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

func (tc ToolContext) checkChangeTargets(ctx context.Context, changes ...FileChange) error {
	var targets []agentpolicy.Target
	for _, change := range changes {
		for _, path := range []string{change.Path, change.FromPath} {
			targets = append(targets, agentpolicy.Target{Path: path, Mutation: true})
		}
	}
	return tc.CheckPolicyTargets(ctx, targets)
}

// ReviewSeparateFileChanges authorizes prepared changes that stand on their own,
// and returns the outcome of each. Refusing one leaves the others. All that need
// a person are shown in one request, and its answer holds for all of them.
func (tc ToolContext) ReviewSeparateFileChanges(ctx context.Context, changes []FileChange) []error {
	outcomes := make([]error, len(changes))
	var asked []FileChange
	var positions []int
	for i, change := range changes {
		if tc.Files.FileChangeAsks != nil {
			err := tc.checkChangeTargets(ctx, change)
			asks := false
			if err == nil {
				asks, err = tc.Files.FileChangeAsks(ctx, change)
			}
			if err != nil {
				outcomes[i] = err
				continue
			}
			if asks {
				asked, positions = append(asked, change), append(positions, i)
				continue
			}
		}
		outcomes[i] = tc.ReviewFileChanges(ctx, change)
	}
	if len(asked) == 0 {
		return outcomes
	}
	answer := tc.ReviewFileChanges(ctx, asked...)
	for _, i := range positions {
		outcomes[i] = answer
	}
	return outcomes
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

// PreviewOmitted stands in for text that a review has no room for.
const PreviewOmitted = "Text preview omitted to keep this review within its content limit. The change identifies its size and content hash."

// FileChangeText returns the text a review shows for one side of a change, or the
// note that stands in for bytes it cannot show.
func FileChangeText(raw []byte, size int64) (string, string) {
	if size > sourceblob.MaxRevisionContentBytes {
		return "", "This file is too large for a text preview. The change identifies its size and content hash."
	}
	if size > int64(len(raw)) {
		return "", PreviewOmitted
	}
	if len(raw) == 0 {
		return "", ""
	}
	text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(sourceblob.MaxRevisionContentBytes))
	if err != nil {
		return "", "This file has no text preview. The change identifies its size and content hash."
	}
	return text, ""
}

// FileBefore describes the existing file a whole-file change replaces. When
// Bytes is omitted (for example, a file above the text preview limit), Size and
// SHA256 still carry what was measured on disk.
type FileBefore struct {
	Exists bool
	Bytes  []byte
	Size   int64
	SHA256 string
}

// FileBeforeBytes constructs a FileBefore from bytes already held in memory.
func FileBeforeBytes(raw []byte, exists bool) FileBefore {
	if !exists {
		return FileBefore{}
	}
	return FileBefore{
		Exists: true,
		Bytes:  raw,
		Size:   int64(len(raw)),
		SHA256: textfile.SHA256(raw),
	}
}

// ContentChange describes a whole-file change whose replacement bytes the caller holds.
func ContentChange(tc ToolContext, path string, before FileBefore, after []byte) FileChange {
	preview := api.ApprovalFileChange{
		Path: path, Operation: string(api.SourceChangeOpCreate),
		AfterSHA256: textfile.SHA256(after), AfterBytes: int64(len(after)),
	}
	innermost := ""
	for _, root := range tc.Source.Roots {
		if rel, err := filepath.Rel(root.Path, path); err == nil && filepath.IsLocal(rel) && len(root.Path) > len(innermost) {
			innermost, preview.RootID, preview.Path = root.Path, root.ID, filepath.ToSlash(rel)
		}
	}
	var beforeNote string
	if before.Exists {
		preview.Operation = string(api.SourceChangeOpWrite)
		preview.BeforeSHA256, preview.BeforeBytes = before.SHA256, before.Size
		preview.Before, beforeNote = FileChangeText(before.Bytes, before.Size)
	}
	preview.After, preview.PreviewNote = FileChangeText(after, preview.AfterBytes)
	if preview.PreviewNote == "" {
		preview.PreviewNote = beforeNote
	}
	return FileChange{Preview: preview, Path: path}
}
