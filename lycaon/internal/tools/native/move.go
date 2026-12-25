package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// MoveTool moves files through the reviewed write capabilities.
type MoveTool struct {
	Boundary *sandbox.Boundary
}

type moveResult struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type moveResponse struct {
	Moved             []moveResult `json:"moved"`
	DestinationCopied []moveResult `json:"destination_copied,omitempty"`
}

// MoveInput is one complete move operation. NoClobber leaves an existing
// destination in place and skips that pair. Directories admits directory
// sources, renamed whole within one root onto an absent destination; the
// rename is journaled like a file rename, so Files history can undo it.
type MoveInput struct {
	Memory      *toolcontract.ProgramMemory `json:"-"`
	Pairs       []FilePair
	NoClobber   bool
	Directories bool
}

// MoveResult lists completed and skipped pairs in order.
type MoveResult struct {
	Moved             []FilePair
	Skipped           []FilePair
	DestinationCopied []FilePair
}

func (t *MoveTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (output string, runErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	pairs, err := parseMovePairs(args)
	if err != nil {
		return "", err
	}
	result, err := t.Move(ctx, MoveInput{Pairs: pairs}, tctx)
	resp := moveResponse{Moved: make([]moveResult, 0, len(result.Moved))}
	for _, pair := range result.Moved {
		resp.Moved = append(resp.Moved, moveResult(pair))
	}
	for _, pair := range result.DestinationCopied {
		resp.DestinationCopied = append(resp.DestinationCopied, moveResult(pair))
	}
	if err != nil {
		if len(resp.Moved)+len(resp.DestinationCopied) > 0 {
			return interruptedMutationBatch(resp, err)
		}
		return "", err
	}
	raw, err := literaljson.Marshal(resp)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Move applies each pair under scope, review and recovery.
func (t *MoveTool) Move(ctx context.Context, in MoveInput, tctx tools.ToolContext) (MoveResult, error) {
	var result MoveResult
	if in.Memory == nil {
		limits, err := toolcontract.CatalogProgramMemoryLimits()
		if err != nil {
			return result, err
		}
		memory, err := toolcontract.NewProgramMemory(limits)
		if err != nil {
			return result, err
		}
		in.Memory = memory
	}
	prof := tctx.ProfileID()
	for _, pair := range in.Pairs {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		fromSlash, toSlash := filepath.ToSlash(pair.From), filepath.ToSlash(pair.To)
		srcResolved, err := t.moveSource(ctx, tctx, pair.From, in.Directories)
		if err != nil {
			return result, err
		}
		dstResolved, err := assertMoveWritePath(ctx, t.Boundary, tctx, pair.To, prof)
		if err != nil {
			return result, err
		}
		crossRoot := srcResolved.External != dstResolved.External || srcResolved.Root.ID != dstResolved.Root.ID ||
			filepath.Clean(srcResolved.Root.Path) != filepath.Clean(dstResolved.Root.Path)
		if in.NoClobber {
			if _, err := os.Lstat(dstResolved.Abs); err == nil {
				result.Skipped = append(result.Skipped, FilePair{From: fromSlash, To: toSlash})
				continue
			}
		}
		if crossRoot && !canRenameOutsideFile(tctx, srcResolved.Abs, dstResolved.Abs) {
			// The copy operation stages and reviews the destination before publication.
			// Remove the source only after that publication succeeds.
			copyOperation, err := (&CopyTool{Boundary: t.Boundary}).Begin(CopyInput{
				Pairs: []FilePair{pair}, Recursive: in.Directories, NoClobber: in.NoClobber,
			}, in.Memory)
			if err != nil {
				return result, err
			}
			copyResult, err := copyOperation.CopyPair(ctx, pair, tctx)
			copyOperation.Close()
			if err != nil {
				for _, copied := range copyResult.Copied {
					result.DestinationCopied = append(result.DestinationCopied, FilePair{From: copied.From, To: copied.To})
				}
				return result, err
			}
			if len(copyResult.Skipped) > 0 {
				result.Skipped = append(result.Skipped, FilePair{From: fromSlash, To: toSlash})
				continue
			}
			if _, err := (&DeleteTool{Boundary: t.Boundary}).Delete(ctx, DeleteInput{
				Memory: in.Memory, Paths: []string{pair.From}, Recursive: in.Directories,
			}, tctx); err != nil {
				result.DestinationCopied = append(result.DestinationCopied, FilePair{From: fromSlash, To: toSlash})
				return result, fmt.Errorf("move %s -> %s after copy: %w", pair.From, pair.To, err)
			}
			result.Moved = append(result.Moved, FilePair{From: fromSlash, To: toSlash})
			continue
		}
		var trees renameTreeReview
		if srcInfo, srcErr := os.Lstat(srcResolved.Abs); srcErr == nil && srcInfo.IsDir() {
			movedSummary, inspectErr := inspectDeleteTree(ctx, t.Boundary, tctx, srcResolved, &dstResolved, prof, in.Memory, nil, false)
			if inspectErr != nil {
				return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, inspectErr)
			}
			trees.moved = movedSummary
			if dstInfo, dstErr := os.Lstat(dstResolved.Abs); dstErr == nil && dstInfo.IsDir() {
				displacedSummary, inspectErr := inspectDeleteTree(ctx, t.Boundary, tctx, dstResolved, nil, prof, in.Memory, nil, false)
				if inspectErr != nil {
					return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, inspectErr)
				}
				trees.displaced = displacedSummary
			}
		}
		if err := renameAgentEntry(ctx, tctx, resolvedMutationTarget(srcResolved), resolvedMutationTarget(dstResolved), in.Memory, trees); err != nil {
			return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, err)
		}
		result.Moved = append(result.Moved, FilePair{From: fromSlash, To: toSlash})
		afterSuccessfulMutationLocations(ctx, tctx, resolvedMutationLocation(srcResolved), resolvedMutationLocation(dstResolved))
	}
	return result, nil
}

// moveSource resolves a file source, or with directories a directory entry
// itself; a link to a directory stays a file-style entry.
func (t *MoveTool) moveSource(ctx context.Context, tctx tools.ToolContext, from string, directories bool) (projectpaths.Resolved, error) {
	prof := tctx.ProfileID()
	entry, err := assertMoveWritePath(ctx, t.Boundary, tctx, from, prof)
	if err != nil {
		return projectpaths.Resolved{}, err
	}
	info, statErr := os.Lstat(entry.Abs)
	if statErr == nil && info.IsDir() && directories {
		return entry, nil
	}
	resolved, err := assertMutationFileSource(ctx, t.Boundary, tctx, from, prof, "move", policycode.MoveNotFound, policycode.MoveIsDirectory, policycode.MoveSymlinkEscape, assertMoveWritePath)
	if err != nil {
		return projectpaths.Resolved{}, err
	}
	if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return entry, nil
	}
	return resolved, nil
}

// Only a rename on one physical history branch can keep the original file ID.
func canRenameOutsideFile(tc tools.ToolContext, from, to string) bool {
	srcRoot, _, srcOK := tc.RecordedWriteLocation(from)
	dstRoot, _, dstOK := tc.RecordedWriteLocation(to)
	if !srcOK || !dstOK || (!srcRoot.Outside && !dstRoot.Outside) {
		return false
	}
	srcBranch, srcErr := tc.SourceBranch(srcRoot.ID)
	dstBranch, dstErr := tc.SourceBranch(dstRoot.ID)
	if srcErr != nil || dstErr != nil || srcBranch != dstBranch {
		return false
	}
	info, err := os.Lstat(from)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	for dir := filepath.Dir(to); ; dir = filepath.Dir(dir) {
		same, err := fspath.SameFilesystem(from, dir)
		if !os.IsNotExist(err) || dir == filepath.Dir(dir) {
			return same
		}
	}
}

func prepareRenamePolicyChanges(ctx context.Context, tctx tools.ToolContext, memory *toolcontract.ProgramMemory, trees renameTreeReview) ([]tools.FileChange, func() error, []sourceeffect.ReviewedFile, func(), error) {
	if len(trees.moved.movedPolicy) == 0 && len(trees.displaced.policyTargets) == 0 {
		return nil, func() error { return nil }, nil, func() {}, nil
	}
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	var checks []func() error
	changes := make([]tools.FileChange, 0, len(trees.moved.movedPolicy)+len(trees.displaced.policyTargets))
	seenMovedTo := make(map[string]bool, len(trees.moved.movedPolicy))
	for _, entry := range trees.moved.movedPolicy {
		after, err := captureAgentFileAt(entry.from.EffectLocation(), ctx, memory, true)
		if err != nil {
			release()
			return nil, nil, nil, nil, err
		}
		if after.release != nil {
			releases = append(releases, after.release)
		}
		before, err := captureRemovedEntry(ctx, entry.to.EffectLocation(), memory, true)
		if err != nil {
			release()
			return nil, nil, nil, nil, err
		}
		if before.release != nil {
			releases = append(releases, before.release)
		}
		m := agentMutation{
			Memory: memory, Op: api.SourceChangeOpRename, AbsPath: entry.to.Abs, FromAbsPath: entry.from.Abs,
			Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size,
			After: after.content, AfterSHA256: after.sha256, AfterSize: after.size, IsDir: after.isDir,
		}
		preview := agentMutationPreview(tctx, m, entry.to.EffectLocation(), entry.from.EffectLocation())
		changes = append(changes, tools.FileChange{Preview: preview, Path: entry.to.Abs, FromPath: entry.from.Abs})
		seenMovedTo[entry.to.Abs] = true
		fromLoc, afterSHA, isDir := entry.from.EffectLocation(), after.sha256, after.isDir
		checks = append(checks, func() error { return verifyMutationSnapshot(ctx, fromLoc, afterSHA, isDir) })
	}
	var displacedReviewed []sourceeffect.ReviewedFile
	for _, target := range trees.displaced.policyTargets {
		before, err := captureRemovedEntry(ctx, target.EffectLocation(), memory, true)
		if err != nil {
			release()
			return nil, nil, nil, nil, err
		}
		if before.release != nil {
			releases = append(releases, before.release)
		}
		displacedReviewed = append(displacedReviewed, sourceeffect.ReviewedFile{Rel: target.ScopeRel, SHA256: before.sha256})
		if seenMovedTo[target.Abs] {
			continue
		}
		m := agentMutation{
			Memory: memory, Op: api.SourceChangeOpDelete, AbsPath: target.Abs,
			Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, IsDir: before.isDir,
		}
		preview := agentMutationPreview(tctx, m, target.EffectLocation(), fseffect.Location{})
		changes = append(changes, tools.FileChange{Preview: preview, Path: target.Abs})
		loc, beforeSHA, isDir := target.EffectLocation(), before.sha256, before.isDir
		checks = append(checks, func() error { return verifyEntrySnapshot(ctx, loc, beforeSHA, isDir) })
	}
	verify := func() error {
		for _, check := range checks {
			if err := check(); err != nil {
				return err
			}
		}
		return nil
	}
	return changes, verify, displacedReviewed, release, nil
}
