package sessions

import (
	"context"
	"errors"
	"path"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/secretharvest"
)

func (i *credentialIndex) nextOrder() uint64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.order++
	return i.order
}

// confirmProject compares what the project's settled roots were read from with
// the disk and reports whether anything changed. With reread set, the changed
// paths are queued to be read again. A root without a settled pass has nothing
// to confirm; its waiter waits for the pass. A root read in full since asked
// needs no comparison.
func (i *credentialIndex) confirmProject(ctx context.Context, projectID string, asked uint64, reread bool) (bool, error) {
	i.mu.Lock()
	var roots []*credentialRoot
	for _, root := range i.roots {
		if root.projectID == projectID && !root.withdrawn && root.ready && root.fullBegan < asked {
			roots = append(roots, root)
		}
	}
	i.mu.Unlock()
	found := false
	for _, root := range roots {
		changed, err := root.evidence.Confirm(ctx, root.path)
		if err != nil {
			return false, err
		}
		if len(changed) == 0 {
			continue
		}
		found = true
		if !reread {
			continue
		}
		i.mu.Lock()
		if root.unconfirmed == nil {
			root.unconfirmed = make(map[string]struct{}, len(changed))
		}
		for _, rel := range changed {
			root.unconfirmed[rel] = struct{}{}
		}
		i.mu.Unlock()
	}
	return found, nil
}

// nextRereadLocked takes the paths found changed on disk. A listed folder reads
// its own credential files, so those are not read twice. It requires i.mu.
func (root *credentialRoot) nextRereadLocked(cov repochange.CredentialWatchCoverage) credentialStep {
	paths := make([]string, 0, len(root.unconfirmed))
	for rel := range root.unconfirmed {
		if _, listed := root.unconfirmed[path.Dir(rel)]; rel == "." || !listed || root.evidence.HasFolder(rel) {
			paths = append(paths, rel)
		}
	}
	clear(root.unconfirmed)
	step := root.makeStep(root.epoch, false, paths, nil, cov, causeChangedOnDisk, reasonChangedOnDisk, root.epoch.Value, 0, 0, 0, 0)
	step.reread = true
	return step
}

// reread reads paths that no longer match their evidence. Every folder with
// evidence was compared in the same confirmation, so a changed folder is
// listed without entering the folders below it that are already known.
func (s credentialScanner) reread(ctx context.Context, root *credentialRoot, paths []string, stats *credentialStepStats) (err error) {
	batch := s.newBatch(root, stats)
	defer func() { err = errors.Join(err, batch.commit()) }()
	for _, rel := range paths {
		if err := s.rereadPath(ctx, root, rel, batch); err != nil {
			return err
		}
	}
	return nil
}

func (s credentialScanner) rereadPath(ctx context.Context, root *credentialRoot, rel string, batch *credentialBatch) error {
	if root.anchor == nil || !root.anchor.acquire() {
		return errCredentialRootIdentityChanged
	}
	defer root.anchor.release()
	handle, info, err := openVerifiedRoot(root.path, root.anchor.identity())
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	target, err := openAnchoredTarget(handle, info, root.path, rel)
	if err != nil {
		return err
	}
	defer target.close()
	if target.outcome != scanTargetTraverse || !target.isDir {
		root.evidence.Forget(rel)
		return s.scanWithCache(ctx, root, rel, batch, newTargetedSpellingCache([]string{rel}, root.known))
	}

	var seeds []repochange.WatchDirectory
	flushSeeds := func() {
		if len(seeds) > 0 {
			repochange.SeedCredentialWatch(ctx, root.path, seeds)
			seeds = nil
		}
	}
	defer flushSeeds()
	seen, walked := map[string]bool{}, map[string]bool{}
	s.listed = map[string]bool{}
	dir := walkDirectory{root: target.dirRoot, info: target.dirInfo}
	if err := s.walkAnchoredDir(ctx, root, dir, rel, target.abs, batch, batch.stats, seen, walked, &seeds, flushSeeds); err != nil {
		return err
	}
	root.evidence.KeepChildren(rel, func(child string) bool { return s.listed[child] || seen[child] })
	var gone []string
	for known := range root.known {
		child := repochange.ChildBeneath(rel, known)
		if child != "" && !seen[known] && (!s.listed[child] || walked[child]) {
			gone = append(gone, known)
		}
	}
	for _, known := range gone {
		if err := batch.observe(secretharvest.FileContent{ProjectID: root.projectID, RootID: root.id, Path: known}, false); err != nil {
			return err
		}
	}
	return nil
}
