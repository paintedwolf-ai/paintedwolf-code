package project

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	if state.Removing && state.TempName != "" {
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
		if !complete && !state.Removing && isStageTempEntry(got.Rel, state.TempName) {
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

func (tree *promotionTree) remove(nonce string) error {
	entries := make(map[string]fseffect.TreeEntry, len(tree.Entries))
	for _, entry := range tree.Entries {
		entries[entry.Rel] = entry
	}
	entries["."] = fseffect.TreeEntry{Rel: ".", Kind: "dir", Mode: tree.RootMode}
	removal := fseffect.TreeRemoval{Entries: entries, Nonce: nonce}
	return removal.Remove(fseffect.PathLocation(tree.StagePath), tree.identity)
}

func (tree *promotionTree) verifyRemoval(p *Promotion) error {
	state, err := loadStageState(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if p.ManifestSHA256 != "" && (state == nil || !state.Removing) {
		if tree.digest != p.ManifestSHA256 {
			return errPreparedCopyChanged
		}
		return nil
	}
	plan, err := loadStageManifest(p)
	if err != nil {
		return err
	}
	return tree.matches(plan, state, false)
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
	if err := writeStageJSON(p, stageManifestFilename, &tree.stageManifest, e.stageHooks); err != nil {
		return err
	}
	state := &stageState{StagePath: tree.StagePath, StageID: tree.identity, Removing: true, TempName: uuid.NewString()}
	if err := writeStageJSON(p, stageStateFilename, state, e.stageHooks); err != nil {
		return err
	}
	if err := tree.requireOriginal(p.SourcePath); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.stageHooks != nil && e.stageHooks.removeTree != nil {
		return e.stageHooks.removeTree(p.StagePath)
	}
	if err := tree.remove(state.TempName); err != nil {
		if errors.Is(err, fseffect.ErrPostcondition) {
			markStageRemovalRefused(p, e.stageHooks)
		}
		return fmt.Errorf("remove prepared workspace: %w", err)
	}
	clearStageRecord(p)
	return nil
}

func (tree *promotionTree) requireOriginal(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect original draft: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("original draft is not a folder")
	}
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open original draft: %w", err)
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
	if !os.SameFile(info, opened) || id == tree.identity {
		return fmt.Errorf("original draft is not an independent folder")
	}
	names, err := dir.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read original draft: %w", err)
	}
	if len(names) == 0 && len(tree.Entries) != 0 {
		return fmt.Errorf("original draft is empty, preserved prepared copy at %s", tree.StagePath)
	}
	return nil
}
