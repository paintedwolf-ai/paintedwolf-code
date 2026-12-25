package sessions

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"

	"github.com/lycaon/lycaon/internal/repochange"
)

func (i *credentialIndex) nextOrder() uint64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.order++
	return i.order
}

// confirmProject compares what the project's settled roots were read from with
// the disk and reports whether anything changed. With reread set, the changed
// paths are queued to be read again. A root without a settled read has nothing
// to confirm; its waiter waits for the read.
func (i *credentialIndex) confirmProject(ctx context.Context, projectID string, asked uint64, reread bool) (bool, error) {
	i.mu.Lock()
	compare := make(map[*credentialRoot]func(context.Context, string) ([]string, error))
	for _, root := range i.roots {
		if root.projectID != projectID || root.withdrawn || !root.ready {
			continue
		}
		compare[root] = root.evidence.Confirm
		if root.fullBegan >= asked {
			compare[root] = root.evidence.Moved
		}
	}
	i.mu.Unlock()
	found := false
	for root, changedIn := range compare {
		changed, err := changedIn(ctx, root.path)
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

// takeUnconfirmedLocked takes the paths found changed on disk. A listed folder
// reads its own credential files, so those are not read twice. It requires i.mu.
func (root *credentialRoot) takeUnconfirmedLocked() []string {
	paths := make([]string, 0, len(root.unconfirmed))
	for rel := range root.unconfirmed {
		if _, listed := root.unconfirmed[path.Dir(rel)]; rel == "." || !listed || root.evidence.HasFolder(rel) {
			paths = append(paths, rel)
		}
	}
	clear(root.unconfirmed)
	// A folder comes before what it holds, with "." always first.
	slices.SortFunc(paths, func(a, b string) int {
		if a == "." && b != "." {
			return -1
		}
		if b == "." && a != "." {
			return 1
		}
		return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	})
	return paths
}

// reread reads paths that no longer match their evidence. Every folder with
// evidence was compared in the same confirmation, so a changed folder is
// listed without entering the folders below it that are already known.
func (s credentialScanner) reread(ctx context.Context, root *credentialRoot, paths []string, stats *credentialStepStats) (err error) {
	handle, info, release, err := root.openAnchored()
	if err != nil {
		return err
	}
	defer release()
	batch := s.newBatch(root, stats)
	defer func() { err = errors.Join(err, batch.commit()) }()
	held := make(map[string]bool, len(paths))
	for _, rel := range paths {
		held[rel] = root.evidence.Has(rel)
	}
	for _, rel := range paths {
		// Listing its folder can retire a name that still opens: a file system
		// may take the old spelling of a renamed entry for the new one.
		if held[rel] && !root.evidence.Has(rel) {
			continue
		}
		if err := s.rereadPath(ctx, root, handle, info, rel, batch); err != nil {
			return err
		}
	}
	return nil
}

func (s credentialScanner) rereadPath(ctx context.Context, root *credentialRoot, handle *os.Root, info fs.FileInfo, rel string, batch *credentialBatch) error {
	s.noteScan(root, rel, batch.stats)
	target, err := openAnchoredTarget(handle, info, root.path, rel)
	if err != nil {
		return err
	}
	defer target.close()
	seen := map[string]bool{}
	if target.outcome == scanTargetTraverse && target.isDir {
		return s.relist(ctx, root, target, batch, seen)
	}
	// What was a file or folder here is gone, or is a file now.
	root.evidence.Forget(rel)
	if target.outcome == scanTargetTraverse && target.leafInfo.Mode().IsRegular() && isCredentialCandidatePath(rel) {
		if err := s.readCandidate(ctx, root, target.dirRoot, target.leafName, rel, target.leafInfo, batch, seen); err != nil {
			return err
		}
	}
	return s.retireKnown(root, batch, func(known string) bool {
		return !seen[known] && (known == rel || repochange.ChildBeneath(rel, known) != "")
	})
}

func (s credentialScanner) relist(ctx context.Context, root *credentialRoot, target anchoredScanTarget, batch *credentialBatch, seen map[string]bool) error {
	walked := map[string]bool{}
	s.listed = map[string]bool{}
	dir := walkDirectory{root: target.dirRoot, info: target.dirInfo}
	if err := s.walkAnchoredDir(ctx, root, dir, target.rel, batch, batch.stats, seen, walked); err != nil {
		return err
	}
	root.evidence.KeepChildren(target.rel, func(child string) bool { return s.listed[child] || seen[child] })
	return s.retireKnown(root, batch, func(known string) bool {
		child := repochange.ChildBeneath(target.rel, known)
		return child != "" && !seen[known] && (!s.listed[child] || walked[child])
	})
}
