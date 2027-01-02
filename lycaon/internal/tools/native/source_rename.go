package native

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// entryRename is what a rename did, also when it failed.
type entryRename struct {
	displaced fseffect.Outcome // removal of what stood at the destination
	moved     fseffect.Outcome
}

type renameDraftState struct {
	identity     string
	after        agentFileEvidence
	before       agentFileEvidence
	fromDraftRev toolcontract.ExecutionRevision
	toDraftRev   toolcontract.ExecutionRevision
	hasFromDraft bool
	hasToDraft   bool
	releases     []func()
}

func (s *renameDraftState) releaseAll() {
	for _, fn := range s.releases {
		if fn != nil {
			fn()
		}
	}
}

func captureRenameInputs(ctx context.Context, tctx tools.ToolContext, from, to mutationTarget, memory *toolcontract.ProgramMemory, revisions ExecutionRevisions, srcResolved, dstResolved projectpaths.Resolved) (renameDraftState, error) {
	var st renameDraftState
	if srcResolved.Abs != "" {
		if draftBytes, draftRev, draftRelease, ok, draftErr := revisions.captureDocument(ctx, tctx, srcResolved, anyDraftSize); draftErr != nil {
			return st, draftErr
		} else if ok {
			st.releases = append(st.releases, draftRelease)
			st.hasFromDraft = true
			st.fromDraftRev = draftRev
			st.after = agentFileEvidence{exists: true, content: draftBytes, sha256: draftRev.ContentSHA256, size: draftRev.ContentBytes}
		}
	}
	if !st.hasFromDraft {
		var err error
		st.identity, err = fspath.EntryIdentity(from.Abs)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.after, err = captureAgentFileAt(from.Location, ctx, memory, true)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.releases = append(st.releases, st.after.release)
	}
	if dstResolved.Abs != "" {
		if draftBytes, draftRev, draftRelease, ok, draftErr := revisions.captureDocument(ctx, tctx, dstResolved, anyDraftSize); draftErr != nil {
			return st, draftErr
		} else if ok {
			st.releases = append(st.releases, draftRelease)
			st.hasToDraft = true
			st.toDraftRev = draftRev
			st.before = agentFileEvidence{exists: true, content: draftBytes, sha256: draftRev.ContentSHA256, size: draftRev.ContentBytes}
		}
	}
	if !st.hasToDraft {
		var err error
		st.before, err = captureRemovedEntry(ctx, to.Location, memory, true)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.releases = append(st.releases, st.before.release)
	}
	return st, nil
}

// renameAgentEntryWithDrafts moves from over to. checked covers what to holds.
func renameAgentEntryWithDrafts(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, from, to mutationTarget, summary deleteTreeSummary, memory *toolcontract.ProgramMemory, revisions ExecutionRevisions, srcResolved, dstResolved projectpaths.Resolved, saveAfterReview bool) (entryRename, error) {
	var done entryRename
	st, err := captureRenameInputs(ctx, tctx, from, to, memory, revisions, srcResolved, dstResolved)
	if err != nil {
		return done, err
	}
	defer st.releaseAll()
	identity, after, before := st.identity, st.after, st.before
	if to.noReplace && before.exists {
		return done, fseffect.ErrDestinationExists
	}
	hasFromDraft, fromDraftRev := st.hasFromDraft, st.fromDraftRev
	hasToDraft, toDraftRev := st.hasToDraft, st.toDraftRev
	beforeSize := before.size
	if (before.isDir && after.isDir) != (summary.identity != "") {
		return done, errMutationSnapshotMoved
	}
	if before.isDir {
		beforeSize = summary.bytes
	}
	mutation := agentMutation{Memory: memory, Begin: to.Begin, Inside: to.Inside, Op: api.SourceChangeOpRename, AbsPath: to.Abs, FromAbsPath: from.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: beforeSize, BeforeFromDraft: hasToDraft,
		After: after.content, AfterSHA256: after.sha256, AfterSize: after.size, AfterFromDraft: hasFromDraft, IsDir: after.isDir}
	if err := mutation.admit(checked, false); err != nil {
		return done, err
	}
	reportMutationIntent(tctx, mutation, to.Location, from.Location, api.AgentIntentOperationMove)
	if err := reviewAgentMutation(ctx, tctx, mutation, to.Location, from.Location, false); err != nil {
		return done, err
	}
	if hasFromDraft {
		if err := revisions.Verify(ctx, tctx, fromDraftRev); err != nil {
			return done, err
		}
		if err := SaveResolvedDrafts(ctx, tctx, srcResolved, false); err != nil {
			return done, err
		}
		identity, err = fspath.EntryIdentity(from.Abs)
		if err != nil {
			return done, err
		}
		savedAfter, readErr := captureAgentFileAt(from.Location, ctx, memory, true)
		if readErr != nil {
			return done, readErr
		}
		if savedAfter.release != nil {
			defer savedAfter.release()
		}
		if savedAfter.sha256 != fromDraftRev.ContentSHA256 {
			return done, &ExecutionRevisionConflict{
				Path:    srcResolved.DisplayPath,
				Pinned:  fromDraftRev,
				Current: currentDiskRevision(fromDraftRev.Role, fromDraftRev.RootID, fromDraftRev.Path, savedAfter.sha256, savedAfter.size),
			}
		}
		after = savedAfter
		mutation.After, mutation.AfterSHA256, mutation.AfterSize, mutation.AfterFromDraft = savedAfter.content, savedAfter.sha256, savedAfter.size, false
	} else if saveAfterReview && srcResolved.Abs != "" {
		if err := SaveResolvedDrafts(ctx, tctx, srcResolved, after.isDir); err != nil {
			return done, err
		}
	}
	if hasToDraft {
		if err := revisions.Verify(ctx, tctx, toDraftRev); err != nil {
			return done, err
		}
		if err := SaveResolvedDrafts(ctx, tctx, dstResolved, false); err != nil {
			return done, err
		}
		savedBefore, readErr := captureRemovedEntry(ctx, to.Location, memory, true)
		if readErr != nil {
			return done, readErr
		}
		if savedBefore.release != nil {
			defer savedBefore.release()
		}
		before = savedBefore
		beforeSize = before.size
		mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize, mutation.BeforeFromDraft = before.content, before.sha256, beforeSize, false
	} else if saveAfterReview && dstResolved.Abs != "" {
		if err := SaveResolvedDrafts(ctx, tctx, dstResolved, before.isDir); err != nil {
			return done, err
		}
	}
	// On a disk that ignores case, the entry at to can be from itself.
	replace := before.exists && strings.EqualFold(from.Abs, to.Abs) && sameEntry(from.Abs, to.Abs)
	if before.exists && before.isDir == after.isDir && !replace {
		// Preserve the replaced entry when native recovery is available.
		displaced := agentMutation{Memory: memory, Begin: to.Begin, Op: api.SourceChangeOpDelete, AbsPath: to.Abs,
			Before: before.content, BeforeSHA256: before.sha256, BeforeSize: beforeSize, IsDir: before.isDir, IsLink: before.isLink, RemovalIdentity: summary.identity, Recursive: before.isDir}
		if before.isDir {
			// The replaced folder is a removal of its own, with what it holds.
			folder := to
			folder.Inside = nil // The review of the move names these.
			removal, err := prepareTreeRemoval(ctx, tctx, folder, to.Location.Rel, summary, memory)
			defer func() { removal.release() }()
			if err != nil {
				return done, err
			}
			removal.mutation.Begin = to.Begin
			if displaced = removal.mutation; displaced.Repositories > 0 || displaced.Unrecoverable || len(removal.policies) > 0 {
				if err := removal.review(ctx, tctx, to.Location); err != nil {
					return done, err
				}
			}
		}
		if _, ok := recoverableRemoval(tctx, displaced); ok {
			if !before.isDir {
				if err := measureAgentRemoval(ctx, tctx, to, &displaced, to.Location.Rel); err != nil {
					return done, err
				}
				if displaced.Unrecoverable {
					if err := reviewAgentMutation(ctx, tctx, displaced, to.Location, fseffect.Location{}, true); err != nil {
						return done, err
					}
				}
			}
			err := discardAgentEntry(ctx, tctx, checked, to, displaced)
			done.displaced = fseffect.OutcomeOf(err)
			if err != nil {
				return done, fmt.Errorf("set aside replaced destination: %w", err)
			}
			mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize = nil, "", 0
		} else if !before.isDir {
			replace = true
		} else {
			if err := checkAgentMutationPolicies(ctx, tctx, displaced); err != nil {
				return done, err
			}
			displaced.begin()
			err := applyWorkerEffect(ctx, tctx, displaced, func() (writeOutcome, error) {
				return entryOutcome(fseffect.RemoveTreeGuarded(to.Location, summary.identity))
			})
			done.displaced = fseffect.OutcomeOf(err)
			if err != nil {
				return done, err
			}
		}
	}
	journal, err := prepareAgentMutation(ctx, tctx, checked, mutation, to.Location, from.Location, false)
	if err != nil {
		return done, err
	}
	err = applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
		if replace {
			return entryOutcome(fseffect.ReplaceByRelocateGuarded(from.Location, to.Location, identity))
		}
		return entryOutcome(fseffect.RelocateGuarded(from.Location, to.Location, identity))
	})
	done.moved = fseffect.OutcomeOf(err)
	return done, err
}
