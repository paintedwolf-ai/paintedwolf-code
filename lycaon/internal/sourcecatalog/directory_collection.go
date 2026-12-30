package sourcecatalog

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
)

func collectDirectoryObservation(ctx context.Context, store *indexStore, dir string, cached DirectoryObservation, held DirectoryReadAdmission, demand func() int, consume func(directoryDiscovery) error) (DirectoryObservation, bool, error) {
	observation := DirectoryObservation{Path: dir, baseSequence: cached.Sequence, Invalidation: store.observationMark(dir), Epoch: repochange.CurrentEpoch(store.root.Path)}
	root, release, err := acquireObservationRoot(ctx, store)
	if err != nil {
		return observation, false, err
	}
	defer release()
	directory, err := openObservationDirectory(ctx, store, root, dir, held)
	if err != nil {
		return observation, false, err
	}
	defer directory.close()
	observation.Stamp, observation.Settled = directory.stamp, directory.settled
	if store.root.Only != "" {
		return observeExactEntry(ctx, store, root, dir, directory, observation, consume)
	}
	candidate := cached.Complete && cached.Failure == "" && cached.Stamp.Known && cached.Stamp == observation.Stamp && cached.Invalidation >= observation.Invalidation && cached.Epoch == observation.Epoch
	if candidate && store.observationFresh(cached) {
		return cached, true, nil
	}
	if policy, ok := held.(interface{ AllowDirectoryCollection() bool }); ok && !policy.AllowDirectoryCollection() {
		return observation, false, ErrDirectoryNamespace
	}
	scan := func(visit func(directoryDiscovery) error) (DirectoryObservation, error) {
		return scanDirectoryObservation(ctx, store, root, directory, observation, held, demand, visit)
	}
	if limit := demand(); candidate && (limit <= 0 || cached.Entries <= limit) {
		// Several membership changes can share the same directory timestamps.
		match, err := matchDirectoryMembership(ctx, store, cached, scan)
		if err != nil {
			return observation, false, err
		}
		if match {
			return cached, true, nil
		}
		if _, err := directory.entries.file.Seek(0, io.SeekStart); err != nil {
			return observation, false, err
		}
	}
	observation, err = scan(consume)
	return observation, false, err
}

func scanDirectoryObservation(ctx context.Context, store *indexStore, root *os.Root, directory *observationDirectory, observation DirectoryObservation, held DirectoryReadAdmission, demand func() int, consume func(directoryDiscovery) error) (DirectoryObservation, error) {
	dir := observation.Path
	store.recordPhysicalDirectoryRead(dir)
	reader := directoryBatch{file: directory.entries}
	store.work.dirReads.Add(1)
	for {
		finish, err := store.stores.broker.Acquire(ctx, observationRequest(store, dir))
		if err != nil {
			return observation, err
		}
		quantum := indexBatchSize
		if maximum := demand(); maximum > 0 {
			quantum = min(quantum, maximum-observation.Entries)
		}
		if quantum <= 0 {
			finish()
			break
		}
		if held != nil {
			if err := held.AdmitDirectoryRead(); err != nil {
				finish()
				return observation, err
			}
		}
		batch, complete, readErr := reader.read(quantum)
		// The nodes follow links, which may lead to another volume.
		finish()
		var nodes []indexNode
		hidden := 0
		if readErr == nil {
			nodes = readObservationNodes(root, directory, dir, batch)
			read := len(nodes)
			nodes = slices.DeleteFunc(nodes, func(node indexNode) bool { return store.root.hidden(node.path) })
			hidden = read - len(nodes)
		}
		if readErr != nil {
			return observation, readErr
		}
		observation.Entries += len(batch) - hidden
		observation.Complete = complete
		if err := consume(directoryDiscovery{nodes: nodes, observation: observation}); err != nil {
			return observation, err
		}
		if complete {
			break
		}
	}
	return observation, nil
}

func observeExactEntry(ctx context.Context, store *indexStore, root *os.Root, dir string, directory *observationDirectory, observation DirectoryObservation, consume func(directoryDiscovery) error) (DirectoryObservation, bool, error) {
	finish, err := store.stores.broker.Acquire(ctx, observationRequest(store, dir))
	if err != nil {
		return observation, false, err
	}
	defer finish()
	name := store.root.Only
	store.recordPhysicalDirectoryRead(dir)
	info, err := root.Lstat(filepath.FromSlash(name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return observation, false, err
	}
	var nodes []indexNode
	if err == nil && info.Mode().IsRegular() {
		nodes = readObservationNodes(root, directory, dir, []directoryEntry{directoryKind{name: name, kind: info.Mode().Type()}})
	}
	observation.Entries, observation.Complete = len(nodes), true
	return observation, false, consume(directoryDiscovery{nodes: nodes, observation: observation})
}

func openObservationDirectory(ctx context.Context, store *indexStore, root *os.Root, dir string, held DirectoryReadAdmission) (*observationDirectory, error) {
	release, err := store.stores.broker.Acquire(ctx, observationRequest(store, dir))
	if err != nil {
		return nil, err
	}
	defer release()
	if held == nil {
		return openConfinedDirectory(root, dir)
	}
	if err := held.AdmitDirectoryRead(); err != nil {
		return nil, err
	}
	file := held.DirectoryFile()
	if file == nil {
		return nil, os.ErrInvalid
	}
	stamp, settled, err := listingStamp(file)
	if err != nil {
		return nil, err
	}
	entries, err := directoryKinds(file)
	if err != nil {
		return nil, err
	}
	return &observationDirectory{entries: entries, resolved: dir, stamp: stamp, settled: settled, privateFilter: repochange.NewPrivateDirectoryFilter(filepath.Join(root.Name(), filepath.FromSlash(dir)))}, nil
}

func acquireObservationRoot(ctx context.Context, store *indexStore) (*os.Root, func(), error) {
	root, release, err := store.navigation.Acquire(ctx, store.root.Path)
	if err != nil {
		return nil, nil, err
	}
	holds.filesystemCall()
	current, err := os.Stat(store.root.Path)
	if err == nil {
		var held os.FileInfo
		held, err = root.Stat(".")
		if err == nil && !os.SameFile(current, held) {
			err = errObservationChanged
		}
	}
	if err == nil && store.root.DirectoryIdentity != "" {
		err = checkAnchoredDirectory(store.root, root)
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	return root, release, nil
}

func checkAnchoredDirectory(expected Root, root *os.Root) error {
	if fspath.CanonicalPath(expected.Path) != expected.Path {
		return os.ErrNotExist
	}
	file, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	identity, err := fspath.FileIdentity(file)
	if err == nil && identity != expected.DirectoryIdentity {
		return os.ErrNotExist
	}
	return err
}
