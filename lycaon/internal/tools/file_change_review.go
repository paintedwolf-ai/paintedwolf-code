package tools

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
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

// LeftOutRecord collects what the walks of one call left out.
type LeftOutRecord struct {
	mu    sync.Mutex
	paths map[string]hitl.HeldRead
	// copies is set when a copy or an archive lacks what was left out.
	copies bool
}

func (r *LeftOutRecord) add(path string, held hitl.HeldRead) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paths == nil {
		r.paths = map[string]hitl.HeldRead{}
	}
	r.paths[path] = held
}

// State puts the count and the kinds of file on the call's result. It says
// nothing when nothing was left out.
func (r *LeftOutRecord) State(out *ToolInvocationOut) {
	if r == nil || out == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.paths) == 0 {
		return
	}
	locations := []string{}
	for _, held := range r.paths {
		if held.Location != "" && !slices.Contains(locations, held.Location) {
			locations = append(locations, held.Location)
		}
	}
	slices.Sort(locations)
	out.Facts = out.Facts.WithFeedback(policycode.FilesLeftOut, map[string]any{"left_out_count": len(r.paths), "left_out_locations": locations, "copy_lacks_files": r.copies}, nil)
}

// leftOutFiles answers for one call what its walks pass over.
type leftOutFiles struct {
	holds  func() *hitl.ReadHolds
	branch string
	names  bool
	// changes are the places the call changes. Its question about one covers
	// everything in it.
	changes []string
	record  *LeftOutRecord

	mu   sync.Mutex
	dirs map[string]string
	left bool
}

// NewLeftOutFiles binds what holds reads of one call to its record. Holds is
// asked for when the first walk needs it.
func NewLeftOutFiles(tc ToolContext, changes []string, holds func() *hitl.ReadHolds) sandbox.LeftOutFiles {
	files := &leftOutFiles{holds: sync.OnceValue(holds), record: tc.Effects.LeftOut, dirs: map[string]string{}}
	if operation := tc.Invocation.NativeOperation; operation != nil {
		files.names = operation.NamesOnly()
	}
	if branch := strings.TrimSpace(tc.Source.WorkerBranchRoot); branch != "" {
		files.branch = fspath.CanonicalPath(branch)
	}
	for _, path := range changes {
		files.changes = append(files.changes, fspath.CanonicalPath(path))
	}
	return files
}

func (l *leftOutFiles) NamesOnly() bool { return l.names }

func (l *leftOutFiles) Key() string {
	if holds := l.holds(); holds != nil {
		return holds.Key
	}
	return ""
}

func (l *leftOutFiles) Holds(path string) bool {
	_, held := l.at(path)
	return held
}

func (l *leftOutFiles) Leave(path string) bool {
	file, held := l.at(path)
	if held {
		l.record.add(filepath.Clean(path), file)
		l.mu.Lock()
		l.left = true
		l.mu.Unlock()
	}
	return held
}

func (l *leftOutFiles) CopyLacks() bool {
	l.mu.Lock()
	left := l.left
	l.mu.Unlock()
	if left && l.record != nil {
		l.record.mu.Lock()
		l.record.copies = true
		l.record.mu.Unlock()
	}
	return left
}

func (l *leftOutFiles) at(path string) (hitl.HeldRead, bool) {
	holds := l.holds()
	if holds == nil {
		return hitl.HeldRead{}, false
	}
	dir, name := filepath.Split(filepath.Clean(path))
	path = filepath.Join(l.canonicalDir(dir), name)
	for _, changed := range l.changes {
		if confine.PathAtOrUnder(path, changed) {
			return hitl.HeldRead{}, false
		}
	}
	named := path
	if l.branch != "" {
		if rel, err := filepath.Rel(l.branch, path); err == nil && filepath.IsLocal(rel) {
			named = rel
		}
	}
	return holds.Of(path, named)
}

// A walk asks for every entry of a directory in turn.
const rememberedDirs = 1024

func (l *leftOutFiles) canonicalDir(dir string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	canonical, ok := l.dirs[dir]
	if !ok {
		canonical = fspath.CanonicalPath(dir)
		if len(l.dirs) >= rememberedDirs {
			clear(l.dirs)
		}
		l.dirs[dir] = canonical
	}
	return canonical
}
