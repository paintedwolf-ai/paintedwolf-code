package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

// MoveTool moves files through the reviewed write capabilities.
type MoveTool struct {
	Boundary *sandbox.Boundary
}

// MoveInput is one complete move operation. NoClobber leaves an existing
// destination in place and skips that pair. Directories admits directory
// sources, renamed whole within one root onto an absent destination; the
// rename is journaled like a file rename, so Files history can undo it.
type MoveInput struct {
	Memory                *toolcontract.ProgramMemory `json:"-"`
	Pairs                 []FilePair
	NoClobber             bool
	Directories           bool
	SaveDraftsAfterReview bool
}

// MoveResult lists completed and skipped pairs in order.
type MoveResult struct {
	Moved             []FilePair
	Skipped           []FilePair
	DestinationCopied []FilePair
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
			exists, err := destinationExists(dstResolved.Abs)
			if err != nil {
				return result, err
			}
			if exists {
				result.Skipped = append(result.Skipped, FilePair{From: fromSlash, To: toSlash})
				continue
			}
		}
		tctx := tctx
		if crossRoot && !canRenameOutsideFile(tctx, srcResolved.Abs, dstResolved.Abs) {
			if err := checkMovedRepositories(ctx, tctx, srcResolved, pair.From); err != nil {
				return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, err)
			}
			// The copy and the removal are one move to a person.
			if tctx, err = ReviewRuledChanges(ctx, tctx, in.Memory, []RuledChange{{Op: api.SourceChangeOpRename, From: srcResolved, To: dstResolved.Abs, Whole: in.Directories}}); err != nil {
				return result, err
			}
			if err := checkCopiedMove(ctx, tctx, srcResolved, dstResolved); err != nil {
				return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, err)
			}
			ctx, err := (&DeleteTool{Boundary: t.Boundary}).reviewMovedRepositories(ctx, tctx, srcResolved, dstResolved, pair.From, in.Memory)
			if err != nil {
				return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, err)
			}
			// The copy operation stages and reviews the destination before publication.
			// Remove the source only after that publication succeeds.
			copyOperation, err := (&CopyTool{Boundary: t.Boundary}).Begin(CopyInput{
				Pairs: []FilePair{pair}, Recursive: in.Directories, NoClobber: in.NoClobber, Moves: true,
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
				Memory: in.Memory, Paths: []string{pair.From}, Recursive: in.Directories, movedTo: dstResolved.Abs,
			}, tctx); err != nil {
				result.DestinationCopied = append(result.DestinationCopied, FilePair{From: fromSlash, To: toSlash})
				return result, fmt.Errorf("move %s -> %s after copy: %w", pair.From, pair.To, err)
			}
			result.Moved = append(result.Moved, FilePair{From: fromSlash, To: toSlash})
			continue
		}
		var summary deleteTreeSummary
		srcInfo, err := os.Lstat(srcResolved.Abs)
		if err != nil && (!os.IsNotExist(err) || !in.SaveDraftsAfterReview) {
			return result, err
		}
		if err == nil && srcInfo.IsDir() {
			dstInfo, statErr := os.Lstat(dstResolved.Abs)
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, statErr)
			}
			if statErr == nil && dstInfo.IsDir() {
				summary, err = inspectDeleteTree(ctx, t.Boundary, tctx, dstResolved, prof, in.Memory, false)
				if err != nil {
					return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, err)
				}
			}
		}
		destination := resolvedMutationTarget(dstResolved)
		if srcInfo != nil && srcInfo.IsDir() {
			if tctx, destination.Inside, err = openRuledTree(ctx, tctx, in.Memory, api.SourceChangeOpRename, srcResolved, dstResolved.Abs); err != nil {
				return result, err
			}
		}
		if in.NoClobber {
			destination.noReplace = true
		}
		checked, err := checkTaken(ctx, tctx, in.Memory, taking{savesDrafts: true}, destination)
		if err != nil {
			return result, err
		}
		var replaced syntaxhealth.Before
		if srcInfo == nil || !srcInfo.IsDir() {
			replaced = textBeforeMove(ctx, destination, in.Memory)
		}
		revisions := ExecutionRevisions{Boundary: t.Boundary, Memory: in.Memory}
		if err := moveAgentEntryWithDrafts(ctx, tctx, checked, resolvedMutationTarget(srcResolved), destination, srcInfo != nil && srcInfo.IsDir(), summary, in.Memory, revisions, srcResolved, dstResolved, in.SaveDraftsAfterReview); err != nil {
			return result, fmt.Errorf("move %s -> %s: %w", pair.From, pair.To, err)
		}
		captureReplacement(ctx, tctx, dstResolved, replaced, in.Memory)
		checked.Report(ctx, tctx)
		result.Moved = append(result.Moved, FilePair{From: fromSlash, To: toSlash})
		afterSuccessfulMutationLocations(ctx, tctx, resolvedMutationLocation(srcResolved), resolvedMutationLocation(dstResolved))
	}
	return result, nil
}

// moveAgentEntry renames a file or folder, and reports what became of it.
func moveAgentEntry(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, from, to mutationTarget, folder bool, summary deleteTreeSummary, memory *toolcontract.ProgramMemory) error {
	return moveAgentEntryWithDrafts(ctx, tctx, checked, from, to, folder, summary, memory, ExecutionRevisions{}, projectpaths.Resolved{}, projectpaths.Resolved{}, false)
}

func moveAgentEntryWithDrafts(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, from, to mutationTarget, folder bool, summary deleteTreeSummary, memory *toolcontract.ProgramMemory, revisions ExecutionRevisions, srcResolved, dstResolved projectpaths.Resolved, saveAfterReview bool) error {
	change := evidence.FileChange{Kind: evidence.FileMoved, Path: to.Abs, From: []string{from.Abs}, Folder: folder}
	recordOrigins, err := evidence.BeginFileChanges(ctx, change)
	if err != nil {
		return err
	}
	var moved, replaced syntaxhealth.Before
	if !folder {
		moved, replaced = textBeforeMove(ctx, from, memory), textBeforeMove(ctx, to, memory)
	}
	done, err := renameAgentEntryWithDrafts(ctx, tctx, checked, from, to, summary, memory, revisions, srcResolved, dstResolved, saveAfterReview)
	switch {
	case done.moved == fseffect.Made:
		recordOrigins(change)
		if folder {
			tctx.MovedFolder(from.Abs, to.Abs)
		} else {
			tctx.MovedText(ctx, from.Abs, to.Abs, moved, replaced)
		}
	case done.moved == fseffect.PerhapsMade:
		change.Kind = evidence.FileJoined
		recordOrigins(change)
	case done.displaced == fseffect.Made:
		recordOrigins(evidence.FileChange{Kind: evidence.FileRemoved, Path: to.Abs, Folder: folder})
	}
	return err
}

// textBeforeMove reads the text at target for the syntax check. A file that is
// no text, or larger than an edit may be, is not read.
func textBeforeMove(ctx context.Context, target mutationTarget, memory *toolcontract.ProgramMemory) syntaxhealth.Before {
	info, err := os.Lstat(target.Abs)
	if errors.Is(err, os.ErrNotExist) {
		return syntaxhealth.Before{}
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > readcaps.MaxMutationBytes {
		return syntaxhealth.Before{Unknown: true}
	}
	held, err := captureAgentFileAt(target.Location, ctx, memory, true)
	if held.release != nil {
		defer held.release()
	}
	text, ok := held.text()
	if err != nil || !held.exists || !ok {
		return syntaxhealth.Before{Unknown: true}
	}
	return syntaxhealth.Before{Text: text, Exists: true}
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
	if os.IsNotExist(statErr) {
		unsaved, unsavedErr := sourceview.HoldsUnsavedText(ctx, tctx, entry)
		if unsavedErr != nil {
			return projectpaths.Resolved{}, unsavedErr
		}
		if unsaved {
			return entry, nil
		}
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

// checkCopiedMove refuses a move that copies before it could overwrite unsaved text.
func checkCopiedMove(ctx context.Context, tc tools.ToolContext, from, to projectpaths.Resolved) error {
	if tc.Source.SourceMutations == nil {
		return nil
	}
	record, _, recorded := agentCommitInputs(tc, agentMutation{Op: api.SourceChangeOpRename, AbsPath: to.Abs, FromAbsPath: from.Abs})
	if !recorded {
		return nil
	}
	return tc.Source.SourceMutations.CheckMove(ctx, record, to.Root.Path)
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
