package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/workspace"
)

// The digest and removal list describe the same reading of the same folder.
type promotionTree struct {
	stageManifest
	draft    *stageManifest
	identity string
	digest   string
}

func inspectPromotionTree(ctx context.Context, path string) (*promotionTree, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errPreparedCopyChanged
	}
	id, err := fspath.EntryIdentity(path)
	if err != nil {
		return nil, err
	}
	entries, mode, digest, err := workspace.PlanTreeExact(ctx, path)
	if err != nil {
		return nil, err
	}
	current, err := fspath.EntryIdentity(path)
	if err != nil {
		return nil, err
	}
	if !fspath.SameEntryAcrossRestart(id, current) {
		return nil, errPreparedCopyChanged
	}
	return &promotionTree{
		stageManifest: stageManifest{StagePath: filepath.Clean(path), RootMode: mode, Entries: entries},
		identity:      id,
		digest:        digest,
	}, nil
}

func (tree *promotionTree) matches(plan *stageManifest, state *stageState, complete bool) error {
	if filepath.Clean(plan.StagePath) != tree.StagePath {
		return errPreparedCopyChanged
	}
	if state == nil || state.StageID == "" {
		if complete || len(tree.Entries) != 0 {
			return errPreparedCopyChanged
		}
		return nil
	}
	if filepath.Clean(state.StagePath) != tree.StagePath || !fspath.SameEntryAcrossRestart(state.StageID, tree.identity) {
		return errPreparedCopyChanged
	}
	expected := make(map[string]fseffect.TreeEntry, len(plan.Entries)+len(state.GitEntries))
	for _, group := range [][]fseffect.TreeEntry{plan.Entries, state.GitEntries} {
		for _, entry := range group {
			expected[entry.Rel] = entry
		}
	}
	if complete && (plan.RootMode != tree.RootMode || len(expected) != len(tree.Entries)) {
		return errPreparedCopyChanged
	}
	if state.Removal != nil && state.TempName != "" {
		present := make(map[string]bool, len(tree.Entries))
		for _, entry := range tree.Entries {
			present[entry.Rel] = true
		}
		for _, entry := range plan.Entries {
			if entry.Kind != "dir" {
				alias := entry.RemovalPath(state.TempName)
				if present[entry.Rel] && present[alias] {
					return errPreparedCopyChanged
				}
				entry.Rel = alias
				expected[entry.Rel] = entry
			}
		}
	}
	for _, got := range tree.Entries {
		if !complete && state.Removal == nil && isStageTempEntry(got.Rel, state.TempName) {
			continue
		}
		want, ok := expected[got.Rel]
		// A copy interrupted before its last step still has writable directories.
		if !complete && got.Kind == "dir" {
			want.Mode = got.Mode
		}
		if !ok || want != got {
			return errPreparedCopyChanged
		}
	}
	return nil
}

type survivingFolder struct {
	path, identity string
}

func (e *PromotionEngine) remove(tree *promotionTree, other survivingFolder, nonce string) error {
	if e.stageHooks != nil && e.stageHooks.removeTree != nil {
		return e.stageHooks.removeTree(tree.StagePath)
	}
	entries := make(map[string]fseffect.TreeEntry, len(tree.Entries))
	for _, entry := range tree.Entries {
		entries[entry.Rel] = entry
	}
	entries["."] = fseffect.TreeEntry{Rel: ".", Kind: "dir", Mode: tree.RootMode}
	removal := fseffect.TreeRemoval{Entries: entries, Nonce: nonce}
	if len(tree.Entries) != 0 && !tree.draft.emptyDraft() {
		removal.BeforeFirstUnlink = func() error {
			if err := other.verify(tree.identity); err != nil {
				return fmt.Errorf("cannot confirm another copy at %s: %w", other.path, err)
			}
			return nil
		}
	}
	return removal.Remove(fseffect.PathLocation(tree.StagePath), tree.identity)
}

func (plan *stageManifest) emptyDraft() bool {
	if plan == nil {
		return false
	}
	for _, entry := range plan.Entries {
		if !finderMetadata(entry.Rel, entry.Kind == "file") {
			return false
		}
	}
	return true
}

func (tree *promotionTree) verifyRemoval(p *Promotion) error {
	state, err := loadStageState(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	resuming := state != nil && state.Removal != nil
	whole := p.ManifestSHA256 != "" && !resuming
	if whole && tree.digest != p.ManifestSHA256 {
		return errPreparedCopyChanged
	}
	plan, err := loadStageManifest(p)
	if p.ManifestSHA256 != "" && errors.Is(err, os.ErrNotExist) {
		if exists, statErr := promotionPathExists(stageFilePath(p, stageManifestFilename)); statErr != nil || exists {
			return errors.Join(err, statErr)
		}
		if whole {
			// Digest-only saves still need an independent surviving draft.
			tree.SourceID, err = fspath.EntryIdentity(p.SourcePath)
			return err
		}
	} else if err != nil {
		return err
	}
	if resuming {
		tree.SourceID = state.Removal.SourceID
		if plan != nil && tree.SourceID != plan.SourceID {
			return errPreparedCopyChanged
		}
		tree.draft = plan
		return tree.matches(state.Removal, state, false)
	}
	tree.SourceID = plan.SourceID
	if whole && state == nil {
		return nil
	}
	tree.draft = plan
	return tree.matches(plan, state, whole)
}

func (e *PromotionEngine) removePreparedCopy(ctx context.Context, p *Promotion) error {
	exists, err := promotionPathExists(p.StagePath)
	if err != nil {
		return err
	}
	if !exists {
		clearStageRecord(p)
		return nil
	}
	tree, err := inspectPromotionTree(ctx, p.StagePath)
	if err == nil {
		err = tree.verifyRemoval(p)
	}
	if err != nil {
		if errors.Is(err, errPreparedCopyChanged) {
			markStageRemovalRefused(p, e.stageHooks)
		}
		return err
	}
	state := &stageState{StagePath: tree.StagePath, StageID: tree.identity, Removal: &tree.stageManifest, TempName: uuid.NewString()}
	if err := writeStageJSON(p, stageStateFilename, state, e.stageHooks); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.remove(tree, survivingFolder{p.SourcePath, tree.SourceID}, state.TempName); err != nil {
		if errors.Is(err, fseffect.ErrPostcondition) {
			markStageRemovalRefused(p, e.stageHooks)
		}
		return fmt.Errorf("remove prepared workspace: %w", err)
	}
	clearStageRecord(p)
	return nil
}

func (other survivingFolder) verify(removing string) error {
	path := other.path
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect folder: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory")
	}
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open folder: %w", err)
	}
	defer func() { _ = dir.Close() }()
	opened, err := dir.Stat()
	if err != nil {
		return err
	}
	id, err := fspath.FileIdentity(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) || id == removing || !fspath.SameEntryAcrossRestart(other.identity, id) {
		return fmt.Errorf("folder is not an independent folder")
	}
	empty, err := folderIsEmpty(dir)
	if err != nil {
		return fmt.Errorf("read folder: %w", err)
	}
	if empty {
		return errors.New("folder is empty")
	}
	return nil
}
