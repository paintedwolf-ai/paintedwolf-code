package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// symlinkBoundaryPrefix returns the shallowest symlink prefix of rel (including rel itself)
// when any path component along rel is a symlink. Used only on watcher-delivered changed paths
// in prepare so full 50k/500k walks incur zero per-ancestor Lstat overhead.
func symlinkBoundaryPrefix(root *os.Root, rel string) (string, bool) {
	if rel == "" || rel == "." {
		return "", false
	}
	parts := strings.Split(rel, "/")
	prefix := ""
	for _, part := range parts {
		if prefix == "" {
			prefix = part
		} else {
			prefix = prefix + "/" + part
		}
		info, err := root.Lstat(filepath.FromSlash(prefix))
		if err != nil {
			return "", false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return prefix, true
		}
	}
	return "", false
}

// checkAdmittedDir validates in O(1) (single Lstat) that dir is a real directory
// (not a symlink or leaf). If not, it converges the catalog row and returns handled=true.
func (w *indexWalk) checkAdmittedDir(ctx context.Context, dir string) (os.FileInfo, bool, error) {
	info, err := w.root.Lstat(filepath.FromSlash(dir))
	if err != nil {
		if dir != "." && errors.Is(err, os.ErrNotExist) {
			if _, parentErr := w.store.stores.Directories.observeUntil(ctx, w.store, normalizeDir(path.Dir(dir)), 0, backgroundwork.PriorityProactive); parentErr != nil {
				return nil, true, w.faultDir(ctx, dir, parentErr)
			}
			return nil, true, w.removeSubtree(ctx, dir, true)
		}
		return nil, true, w.faultDir(ctx, dir, err)
	}
	if dir != "." && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		if _, parentErr := w.store.stores.Directories.observeUntil(ctx, w.store, normalizeDir(path.Dir(dir)), 0, backgroundwork.PriorityProactive); parentErr != nil {
			return nil, true, w.faultDir(ctx, dir, parentErr)
		}
		return nil, true, w.writeLeaf(ctx, dir, info)
	}
	return info, false, nil
}

// Filesystem waits release the writer transaction.
func (w *indexWalk) visitDir(ctx context.Context, dir string) error {
	if reason := w.policy.boundaryPath(dir, true); reason != "" {
		if err := w.begin(ctx); err != nil {
			return err
		}
		return w.cut(ctx, indexCut{Dir: dir, Reason: sandbox.BoundaryLazy})
	}
	preInfo, handled, err := w.checkAdmittedDir(ctx, dir)
	if handled || err != nil {
		return err
	}
	preStamp := fspath.ObserveFile(preInfo)
	if err := w.begin(ctx); err != nil {
		return err
	}
	limit, err := w.budget.observationLimit(ctx, w.tx, dir)
	if err != nil {
		return err
	}
	if err := w.releaseForObservation(ctx); err != nil {
		return err
	}
	observation, err := w.directoryObservation(ctx, dir, limit)
	if err != nil {
		if errors.Is(err, os.ErrInvalid) || errors.Is(err, os.ErrNotExist) {
			if dir != "." {
				if _, parentErr := w.store.stores.Directories.observeUntil(ctx, w.store, normalizeDir(path.Dir(dir)), 0, backgroundwork.PriorityProactive); parentErr != nil {
					return w.faultDir(ctx, dir, parentErr)
				}
			}
		}
		if errors.Is(err, os.ErrInvalid) {
			info, statErr := w.root.Lstat(filepath.FromSlash(dir))
			if statErr != nil {
				return w.faultDir(ctx, dir, statErr)
			}
			return w.writeLeaf(ctx, dir, info)
		}
		return w.faultDir(ctx, dir, err)
	}
	info, handled, err := w.checkAdmittedDir(ctx, dir)
	if handled || err != nil {
		return err
	}
	postStamp := fspath.ObserveFile(info)
	if dir != "." && observation.Stamp.Known && (observation.Stamp != postStamp || observation.Stamp != preStamp) {
		// Cached or concurrently observed directory stamp does not match the admitted
		// lexical directory on disk (e.g. concurrent alias/replacement); invalidate and re-observe once.
		w.store.mu.Lock()
		w.store.invalidateObservationsLocked([]string{dir})
		w.store.mu.Unlock()
		observation, err = w.directoryObservation(ctx, dir, limit)
		if err != nil {
			return w.faultDir(ctx, dir, err)
		}
		info, handled, err = w.checkAdmittedDir(ctx, dir)
		if handled || err != nil {
			return err
		}
		if observation.Stamp.Known && observation.Stamp != fspath.ObserveFile(info) {
			return w.faultDir(ctx, dir, os.ErrInvalid)
		}
	}
	bounded := limit > 0 && observation.Entries >= limit
	if !observation.Complete && !bounded {
		return errors.New("directory discovery ended before its publication completed")
	}
	if err := w.begin(ctx); err != nil {
		return err
	}
	writer, err := newIndexWriter(ctx, w.tx)
	if err != nil {
		return err
	}
	err = writer.write(ctx, w.node(dir, info))
	writer.close()
	if err != nil {
		return err
	}
	after := ""
	counted := 0
	for {
		if err := w.releaseForObservation(ctx); err != nil {
			return err
		}
		nodes, next, readErr := w.readObservedIndexNodes(ctx, dir, observation.Sequence, after)
		if readErr != nil {
			return readErr
		}
		if next == "" {
			break
		}
		if err := w.begin(ctx); err != nil {
			return err
		}
		cut, chargeErr := w.budget.charge(ctx, w.tx, dir, len(nodes))
		if chargeErr != nil {
			return chargeErr
		}
		if err := w.admitObservedNodes(ctx, nodes, observation.Sequence); err != nil {
			return err
		}
		counted += len(nodes)
		w.pending += len(nodes)
		if cut.fell() {
			return w.cut(ctx, cut)
		}
		if err := w.maybePublish(ctx); err != nil {
			return err
		}
		after = next
	}
	// Count entries excluded from this consumer.
	if err := w.begin(ctx); err != nil {
		return err
	}
	cut, err := w.budget.charge(ctx, w.tx, dir, observation.Entries-counted)
	if err != nil {
		return err
	}
	if cut.fell() {
		return w.cut(ctx, cut)
	}
	if bounded && w.budget.limits.DirectoryEntries > 0 && observation.Entries > w.budget.limits.DirectoryEntries {
		return w.cut(ctx, indexCut{Dir: dir, Reason: sandbox.BoundaryDirectoryCap})
	}
	if _, err = w.tx.ExecContext(ctx, "UPDATE nodes SET refused='' WHERE path=?", dir); err != nil {
		return err
	}
	if err := w.pruneIndexMembership(ctx, dir, observation.Sequence); err != nil {
		return err
	}
	return w.completeDir(ctx, dir, observation.Sequence)
}

func (w *indexWalk) directoryObservation(ctx context.Context, dir string, limit int) (DirectoryObservation, error) {
	observation, err := w.store.readObservation(ctx, dir)
	if err == nil && w.store.observationFresh(observation) {
		return observation, nil
	}
	if err != nil && !errors.Is(err, pagedview.ErrMissing) {
		return DirectoryObservation{}, err
	}
	return w.store.stores.Directories.observeUntil(ctx, w.store, dir, limit, backgroundwork.PriorityProactive)
}

// Each page reads one structural snapshot, then releases it before metadata I/O.
func (w *indexWalk) observedIndexNodes(ctx context.Context, dir string, sequence int64, after string) ([]indexNode, string, error) {
	navigation, err := openNavigation(ctx, w.store)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = navigation.Close() }()
	children, err := navigation.Children(ctx, dir)
	if err != nil {
		return nil, "", err
	}
	entries, err := children.ReadAfter(ctx, after, indexBatchSize)
	if err != nil || len(entries) == 0 {
		return nil, "", err
	}
	nodes := make([]indexNode, 0, len(entries))
	for _, entry := range entries {
		if entry.Value.Sequence == sequence && !skippedIndexPath(entry.Value.Path) {
			nodes = append(nodes, indexNode{path: entry.Value.Path, name: path.Base(entry.Value.Path),
				isDir: directoryOrderKind(entry.Key), isSymlink: entry.Value.Symlink})
		}
	}
	return nodes, entries[len(entries)-1].Key, nil
}

func (w *indexWalk) readObservedIndexNodes(ctx context.Context, dir string, sequence int64, after string) ([]indexNode, string, error) {
	nodes, next, err := w.observedIndexNodes(ctx, dir, sequence, after)
	if err != nil || len(nodes) == 0 {
		return nodes, next, err
	}
	within := filepath.Join(w.store.root.Path, filepath.FromSlash(dir))
	ctx, finishMetadata, err := admitMetadata(ctx, w.store.stores.broker, backgroundwork.Request{
		Lane: w.store.root.Path, Priority: backgroundwork.PriorityProactive,
		Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
	}, w.store.volumes.current(w.store.stores, w.store.root.Path), within)
	if err != nil {
		return nil, "", err
	}
	defer finishMetadata()
	directory, err := w.root.OpenRoot(filepath.FromSlash(dir))
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = directory.Close() }()
	observed := nodes[:0]
	for _, structural := range nodes {
		if err := nextMetadataEntry(ctx, filepath.Join(within, path.Base(structural.path))); err != nil {
			return nil, "", err
		}
		info, err := directory.Lstat(path.Base(structural.path))
		w.store.work.metadataReads.Add(1)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		node := w.node(structural.path, info)
		if structural.isSymlink {
			node.isDir = structural.isDir
		}
		observed = append(observed, node)
	}
	return observed, next, nil
}

// Search enrichment never changes structural generations.
func (w *indexWalk) admitObservedNodes(ctx context.Context, nodes []indexNode, sequence int64) error {
	writer, err := newObservedIndexWriter(ctx, w.tx)
	if err != nil {
		return err
	}
	defer writer.close()
	var directories []any
	var directoryValues []string
	for _, node := range nodes {
		if !w.policy.selects(node.path, node.isDir) {
			continue
		}
		if node.isDir && w.policy.boundaryDir(node.path) != "" {
			node.refused = sandbox.BoundaryLazy
		}
		if node.name == "" {
			continue
		}
		if err := writer.writeObserved(ctx, node, sequence); err != nil {
			return err
		}
		if node.isDir && !node.isSymlink && node.refused != sandbox.BoundaryLazy {
			directoryValues = append(directoryValues, "(?,?)")
			directories = append(directories, node.path, w.policy.deferDir(node.path))
		}
	}
	if len(directories) > 0 {
		// #nosec G202 -- Only placeholder tuples are composed; frontier values are bound.
		_, err := w.tx.ExecContext(ctx, "INSERT OR IGNORE INTO frontier(path,deferred) VALUES "+strings.Join(directoryValues, ","), directories...)
		return err
	}
	return nil
}

func (w *indexWalk) pruneIndexMembership(ctx context.Context, dir string, sequence int64) error {
	for {
		if err := w.begin(ctx); err != nil {
			return err
		}
		var stale string
		err := w.tx.QueryRowContext(ctx, "SELECT path FROM nodes WHERE parent=? AND first_listed<>? AND indexed=1 LIMIT 1", dir, sequence).Scan(&stale)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := w.removeSubtree(ctx, stale, true); err != nil {
			return err
		}
	}
}
