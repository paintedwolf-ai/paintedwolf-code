package tools

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
	// Authored is the text the agent proposed when a document owner carried it
	// onto text the person has typed since.
	Authored *string
}

// ChangesContent reports a change that puts other bytes at Path. Removals,
// metadata, folders and staging do not.
func (c FileChange) ChangesContent() bool {
	p := c.Preview
	if p.Target == FileChangeTargetIndex {
		return false
	}
	return c.FromPath != "" || p.AfterSHA256 != "" && p.AfterSHA256 != p.BeforeSHA256
}

// EditsExisting reports a change that gives a file already at Path other
// content, however the bytes get there. A creation or a removal does not.
func (c FileChange) EditsExisting() bool {
	p := c.Preview
	return c.ChangesContent() && p.BeforeSHA256 != "" && p.AfterSHA256 != "" && p.AfterSHA256 != p.BeforeSHA256
}

// ProposedText is the change a tool proposes to the text at path; a nil before
// creates the file.
func ProposedText(path string, before *string, after string) FileChange {
	change := FileChange{Path: path, Preview: api.ApprovalFileChange{Path: path, Operation: string(api.SourceChangeOpCreate), AfterSHA256: textfile.SHA256([]byte(after))}}
	if before != nil {
		change.Preview.Operation = string(api.SourceChangeOpWrite)
		change.Preview.BeforeSHA256 = textfile.SHA256([]byte(*before))
	}
	return change
}

// RuleNames are the tool names a review rule may use for this change by tool:
// its own and the retired tools whose work the change does.
func (c FileChange) RuleNames(tool string) []string {
	names := []string{tool}
	for _, former := range toolcontract.FormerTools(tool, c.EditsExisting()) {
		if former != tool {
			names = append(names, former)
		}
	}
	return names
}

// FileChangeReviewer runs the ordinary approval gate with prepared file evidence.
type FileChangeReviewer func(context.Context, []FileChange) error

// ReviewFileChanges authorizes prepared changes before they reach their destinations.
func (tc ToolContext) ReviewFileChanges(ctx context.Context, changes ...FileChange) error {
	if err := ctx.Err(); err != nil {
		return err
	}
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
// native tool's preview carries, so review and gate hash to one key.
type contentReviews struct {
	mu sync.Mutex
	// decided maps a reviewed proposal to the final bytes the person approved.
	decided map[contentReviewKey]string
	// covered holds approved final bytes the gate releases exactly once.
	covered map[contentReviewKey]bool
	// approved holds the final text the person approved for each path.
	approved map[approvedTextKey]bool
}

type approvedTextKey struct {
	path string
	text [32]byte
}

func approvedText(path, text string) approvedTextKey {
	return approvedTextKey{fspath.CanonicalPath(path), sha256.Sum256([]byte(text))}
}

type contentReviewKey struct {
	path          string
	before, after [32]byte
}

// contentReview keys the reviewed text. A decoded preview has no byte order
// mark, so one left in program output does not make another change of it.
func contentReview(path, before, after string) contentReviewKey {
	return contentReviewKey{fspath.CanonicalPath(path), reviewedTextHash(before), reviewedTextHash(after)}
}

func reviewedTextHash(text string) [32]byte {
	return sha256.Sum256([]byte(strings.TrimPrefix(text, "\ufeff")))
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
	if r.approved == nil {
		r.approved = make(map[approvedTextKey]bool)
	}
	r.approved[approvedText(path, final)] = true
}

// AuthoredContentApproved reports a change whose authored text the person
// approved in this invocation; what else it holds is the person's own typing.
func (tc ToolContext) AuthoredContentApproved(change FileChange) bool {
	r := tc.Files.contentReviews
	if r == nil || change.Authored == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.approved[approvedText(change.Path, *change.Authored)]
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
