package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// removedText is the text a regular file holds just before its removal, for
// the result's diff. Anything the host does not serve as editable text, such
// as a binary or oversized file, a link or a directory, has none.
func removedText(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, info os.FileInfo) *string {
	if !info.Mode().IsRegular() {
		return nil
	}
	text, err := sourceview.LoadText(ctx, "delete", sourceview.AccessMutate, tctx, resolved)
	if err != nil {
		return nil
	}
	return &text.Content
}

// DeleteTool removes files and empty directories within write scope.
type DeleteTool struct {
	Boundary *sandbox.Boundary
}

// DeleteInput is one complete delete operation. Recursive removes each tree
// as one reviewed, recoverable operation. A tree exceeding the history
// owner's recovery byte quota requires explicit permanent-removal review. Force skips operands that do not exist.
type DeleteInput struct {
	Memory                *toolcontract.ProgramMemory     `json:"-"`
	ExpectedRevision      *toolcontract.ExecutionRevision `json:"-"`
	ExpectedLink          bool                            `json:"-"`
	Paths                 []string
	FilesOnly             bool
	DirectoriesOnly       bool
	Recursive             bool
	Force                 bool
	SaveDraftsAfterReview bool
	// Matched is set when the caller states all content that it removes, as a patch does.
	Matched bool
	// movedTo is where the one selected entry was copied before its removal.
	movedTo string
}

// DeleteResult lists removed entries in removal order, including the entries
// already removed when a later one fails.
type DeleteResult struct {
	Deleted []string
}

// Delete performs the complete removal under scope, review and recovery.
func (t *DeleteTool) Delete(ctx context.Context, in DeleteInput, tctx tools.ToolContext) (DeleteResult, error) {
	var result DeleteResult
	if in.Memory == nil {
		limits, err := toolcontract.CatalogProgramMemoryLimits()
		if err != nil {
			return result, err
		}
		in.Memory, err = toolcontract.NewProgramMemory(limits)
		if err != nil {
			return result, err
		}
	}
	remove := func(tctx tools.ToolContext, path string) error {
		return t.deletePath(ctx, in, path, tctx, &result)
	}
	ctx, err := ReviewBatch(ctx, tctx, in.Paths, remove)
	if err != nil {
		return result, err
	}
	for _, path := range in.Paths {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := remove(tctx, path); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (t *DeleteTool) prepareDeleteDraft(ctx context.Context, in DeleteInput, relSlash string, resolved projectpaths.Resolved, tctx tools.ToolContext) (*agentFileEvidence, func() (agentFileEvidence, error), func(), error) {
	revisions := ExecutionRevisions{Boundary: t.Boundary, Memory: in.Memory}
	unsaved, unsavedErr := sourceview.HoldsUnsavedText(ctx, tctx, resolved)
	if unsavedErr != nil {
		return nil, nil, nil, unsavedErr
	}
	if in.ExpectedRevision != nil && (in.ExpectedRevision.Mode == toolcontract.AcceptedDocumentRevision || unsaved) {
		if err := revisions.Verify(ctx, tctx, *in.ExpectedRevision); err != nil {
			return nil, nil, nil, err
		}
	}
	if !unsaved {
		return nil, nil, nil, nil
	}
	draftBytes, draftRev, draftRelease, ok, draftErr := revisions.captureDocument(ctx, tctx, resolved, anyDraftSize)
	if draftErr != nil || !ok {
		return nil, nil, nil, draftErr
	}
	draftEvidence := &agentFileEvidence{
		exists:  true,
		content: draftBytes,
		sha256:  draftRev.ContentSHA256,
		size:    draftRev.ContentBytes,
	}
	pin := draftRev
	if in.ExpectedRevision != nil {
		pin = *in.ExpectedRevision
	}
	beforeRemove := func() (agentFileEvidence, error) {
		if err := revisions.Verify(ctx, tctx, pin); err != nil {
			return agentFileEvidence{}, err
		}
		if err := SaveResolvedDrafts(ctx, tctx, resolved, false); err != nil {
			return agentFileEvidence{}, err
		}
		saved, err := captureRemovedEntry(ctx, resolved.EffectLocation(), in.Memory, true)
		if err != nil {
			return agentFileEvidence{}, err
		}
		if saved.isDir || saved.isLink != in.ExpectedLink || saved.sha256 != pin.ContentSHA256 || saved.size != pin.ContentBytes {
			if saved.release != nil {
				saved.release()
			}
			display := resolved.DisplayPath
			if display == "" {
				display = relSlash
			}
			return agentFileEvidence{}, &ExecutionRevisionConflict{
				Path:    display,
				Pinned:  pin,
				Current: currentDiskRevision(pin.Role, pin.RootID, pin.Path, saved.sha256, saved.size),
			}
		}
		return saved, nil
	}
	return draftEvidence, beforeRemove, draftRelease, nil
}

func (t *DeleteTool) deletePath(ctx context.Context, in DeleteInput, path string, tctx tools.ToolContext, result *DeleteResult) error {
	prof := tctx.ProfileID()
	relSlash := filepath.ToSlash(path)
	resolved, err := assertDeleteWritePath(ctx, t.Boundary, tctx, path, prof)
	if err != nil {
		return err
	}
	draftEvidence, beforeRemove, releaseDraft, err := t.prepareDeleteDraft(ctx, in, relSlash, resolved, tctx)
	if err != nil {
		return err
	}
	if releaseDraft != nil {
		defer releaseDraft()
	}
	target := resolvedMutationTarget(resolved)
	target.MovedTo = in.movedTo
	recordOrigins, err := evidence.BeginFileChanges(ctx)
	if err != nil {
		return fmt.Errorf("delete %s: %w", path, err)
	}
	info, err := os.Lstat(resolved.Abs)
	if err != nil {
		if os.IsNotExist(err) {
			if draftEvidence != nil {
				info = nil
			} else {
				if in.ExpectedRevision != nil {
					display := resolved.DisplayPath
					if display == "" {
						display = relSlash
					}
					return &ExecutionRevisionConflict{Path: display, Pinned: *in.ExpectedRevision, Cause: err}
				}
				if in.Force {
					return nil
				}
				return &toolrejection.ToolReject{Code: policycode.DeleteNotFound, Data: map[string]any{"path": relSlash}}
			}
		} else {
			return fmt.Errorf("delete %s: %w", path, err)
		}
	}
	recordRemoval := func(err error) {
		if fseffect.OutcomeOf(err) == fseffect.Made {
			recordOrigins(evidence.FileChange{Kind: evidence.FileRemoved, Path: resolved.Abs, Folder: info != nil && info.IsDir()})
		}
	}
	if in.DirectoriesOnly && (info == nil || !info.IsDir()) {
		return syscall.ENOTDIR
	}
	var checked sourceview.Checked
	switch {
	case in.movedTo != "":
		checked = sourceview.MovedAway(target.Abs, in.movedTo)
	case info != nil && info.IsDir() && !in.Recursive:
		checked = sourceview.EmptyFolder(target.Abs)
	case in.Matched:
		checked = sourceview.Edited(target.Abs)
	case info != nil && info.IsDir() && in.FilesOnly:
	default:
		if checked, err = checkTaken(ctx, tctx, in.Memory, taking{removes: true, savesDrafts: true}, target); err != nil {
			return err
		}
	}
	if info != nil && info.IsDir() {
		if in.FilesOnly {
			return &toolrejection.ToolReject{Code: policycode.DeleteIsDirectory, Data: map[string]any{"path": relSlash}}
		}
		if !in.Recursive {
			children, readErr := countMutationChildren(ctx, resolved.EffectLocation(), in.Memory)
			if readErr != nil {
				return fmt.Errorf("delete %s: %w", relSlash, readErr)
			}
			if children > 0 {
				return &toolrejection.ToolReject{Code: policycode.DeleteNotEmpty, Data: map[string]any{"path": relSlash, "entries": children}}
			}
		}
		if in.Recursive {
			if tctx, target.Inside, err = openRuledTree(ctx, tctx, in.Memory, api.SourceChangeOpDelete, resolved, ""); err != nil {
				return err
			}
			summary, inspectErr := inspectDeleteTree(ctx, t.Boundary, tctx, resolved, prof, in.Memory, true)
			if inspectErr != nil {
				return inspectErr
			}
			displayPath := relSlash
			if resolved.DisplayPath != "" {
				displayPath = filepath.ToSlash(resolved.DisplayPath)
			} else if resolved.ScopeRel != "" {
				displayPath = filepath.ToSlash(resolved.ScopeRel)
			}
			var afterReview func() error
			if in.SaveDraftsAfterReview {
				afterReview = func() error {
					return SaveResolvedDrafts(ctx, tctx, resolved, true)
				}
			}
			err := removeAgentTreeWithDrafts(ctx, tctx, checked, target, displayPath, summary, in.Memory, afterReview)
			recordRemoval(err)
			if err != nil {
				return fmt.Errorf("delete %s: %w", relSlash, err)
			}
			checked.Report(ctx, tctx)
			result.Deleted = append(result.Deleted, summary.deleted...)
			result.Deleted = append(result.Deleted, relSlash)
			afterSuccessfulMutationResolved(ctx, tctx, resolved)
			return nil
		}
	}
	var removed *string
	if draftEvidence != nil {
		s := string(draftEvidence.content)
		removed = &s
	} else {
		removed = removedText(ctx, tctx, resolved, info)
	}
	if draftEvidence == nil && in.SaveDraftsAfterReview {
		descendants := info != nil && info.IsDir()
		beforeRemove = func() (agentFileEvidence, error) {
			if err := SaveResolvedDrafts(ctx, tctx, resolved, descendants); err != nil {
				return agentFileEvidence{}, err
			}
			return captureRemovedEntry(ctx, resolved.EffectLocation(), in.Memory, true)
		}
	}
	kind := fseffect.RemoveFile
	if info != nil && info.IsDir() {
		kind = fseffect.RemoveFolder
	} else if info != nil && info.Mode()&os.ModeSymlink != 0 {
		kind = fseffect.RemoveLink
	}
	err = removeAgentPathDraft(ctx, tctx, checked, target, kind, in.Memory, in.ExpectedRevision, in.ExpectedLink, draftEvidence, beforeRemove)
	recordRemoval(err)
	if err != nil {
		var conflict *ExecutionRevisionConflict
		if errors.As(err, &conflict) {
			return conflict
		}
		return fmt.Errorf("delete %s: %w", relSlash, err)
	}
	checked.Report(ctx, tctx)
	if removed != nil {
		captureFileEdit(tctx, resolved, textEdit{before: removed, deleted: true})
	}
	result.Deleted = append(result.Deleted, relSlash)
	afterSuccessfulMutationResolved(ctx, tctx, resolved)
	return nil
}

type deleteTreeSummary struct {
	identity      string
	bytes         int64
	policyTargets []projectpaths.Resolved
	deleted       []string
}

func (s deleteTreeSummary) review(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory) ([]sourceeffect.ReviewedFile, error) {
	var reviewed []sourceeffect.ReviewedFile
	for _, target := range s.policyTargets {
		item, err := reviewAgentTreePolicyRemoval(ctx, tc, target, memory)
		if err != nil {
			return nil, err
		}
		reviewed = append(reviewed, item)
	}
	return reviewed, nil
}

func inspectDeleteTree(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, selected projectpaths.Resolved, prof string, memory *toolcontract.ProgramMemory, recordDeleted bool) (deleteTreeSummary, error) {
	var summary deleteTreeSummary
	checkPins := len(tctx.Turn.TurnWritePinGlobs) > 0
	classifyPolicy := confine.AgentPolicyClassifier(tools.ConfineRootsForAction(tctx)...)
	root, err := fseffect.OpenReadRoot(selected.EffectLocation().Root)
	if err != nil {
		return summary, err
	}
	defer func() { _ = root.Close() }()
	visit := func(rel string, info os.FileInfo) error {
		if rel == "." {
			return nil
		}
		full := filepath.Join(selected.Abs, rel)
		childRel := filepath.ToSlash(filepath.Join(selected.ScopeRel, rel))
		_, policy := classifyPolicy(full)
		_, deniedGit := tools.IsGitInternalsWritePath(childRel)
		if checkPins || policy || deniedGit || tools.IsSensitivePath(childRel) {
			target, err := assertDeleteWritePath(ctx, b, tctx, full, prof)
			if err != nil {
				return err
			}
			if policy {
				summary.policyTargets = append(summary.policyTargets, target)
			}
		}
		if !info.IsDir() {

			if info.Mode().IsRegular() {
				summary.bytes += info.Size()
			}
			if recordDeleted {
				summary.deleted = append(summary.deleted, childRel)
			}
		}
		return nil
	}
	var after func(string, os.FileInfo) error
	if recordDeleted {
		after = func(rel string, _ os.FileInfo) error {
			if rel != "." {
				summary.deleted = append(summary.deleted, filepath.ToSlash(filepath.Join(selected.ScopeRel, rel)))
			}
			return nil
		}
	}
	opened := func(dir *os.File) error {
		identity, err := fspath.FileIdentity(dir)
		summary.identity = identity
		return err
	}
	err = walkMutationTree(ctx, root, selected.EffectLocation().Rel, ".", opened, nil, nil, visit, after, memory)
	return summary, err
}

func countMutationChildren(ctx context.Context, location fseffect.Location, memory *toolcontract.ProgramMemory) (int, error) {
	release, err := memory.ReserveProgramState(ctx, 2*128*int64(2048+len(location.Root)+len(location.Rel)))
	if err != nil {
		return 0, err
	}
	defer release()
	dir, err := projectpaths.OpenForHost(location.Root, location.Rel)
	if err != nil {
		return 0, err
	}
	defer func() { _ = dir.Close() }()
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		entries, err := dir.ReadDir(128)
		count += len(entries)
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

// RecursiveCaps bound one recursive mutation's files and regular-file bytes so
// every entry stays within source-ledger recovery.
type RecursiveCaps struct {
	Files, Bytes int64
}

// CatalogRecursiveCaps are the frozen catalog's recursive_mutation_files and
// recursive_mutation_bytes ceilings.
func CatalogRecursiveCaps() (RecursiveCaps, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return RecursiveCaps{}, err
	}
	var caps RecursiveCaps
	for _, limit := range catalog.Language.Limits {
		switch limit.ID {
		case "recursive_mutation_files":
			caps.Files = limit.Maximum
		case "recursive_mutation_bytes":
			caps.Bytes = limit.Maximum
		}
	}
	if caps.Files < 1 || caps.Bytes < 1 {
		return RecursiveCaps{}, fmt.Errorf("compiled language is missing recursive mutation ceilings")
	}
	return caps, nil
}

func (c RecursiveCaps) resolve() (RecursiveCaps, error) {
	if c.Files > 0 && c.Bytes > 0 {
		return c, nil
	}
	return CatalogRecursiveCaps()
}

func recursiveCapRefusal(limit, unit string, maximum, observed int64, path string) error {
	return &toolrejection.ToolReject{Code: policycode.CommandLimitExceeded, Data: map[string]any{
		"path": path, "limit_id": limit, "resource_unit": unit, "maximum": maximum, "observed": observed}}
}
