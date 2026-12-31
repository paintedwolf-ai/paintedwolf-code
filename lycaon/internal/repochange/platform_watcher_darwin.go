//go:build darwin && cgo

package repochange

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
)

const (
	fseventsLatency    = 25 * time.Millisecond
	fseventsQueueLimit = 4096
	// PlatformBarrierOrdered is false on Darwin because macOS fseventsd can
	// reorder batches across paths and sentinels under load.
	PlatformBarrierOrdered = false
)

type fseventsWatchRoot struct {
	logical, resolved string
	pump              *fseventsStreamPump
}

type fseventsDelivery struct {
	event  fsnotify.Event
	resync bool
}

type fseventsStreamPump struct {
	stream *fsevents.EventStream
	lease  *descriptors.Lease
	stop   chan struct{}
	done   chan struct{}
}

// Native streams cover roots recursively and add external metadata trees.
type fseventsPlatformWatcher struct {
	opening   watchOpening
	events    chan fsnotify.Event
	resync    chan struct{}
	errors    chan error
	done      chan struct{}
	wake      chan struct{}
	wg        sync.WaitGroup
	once      sync.Once
	streamsMu sync.Mutex

	mu sync.Mutex
	// The first root lives until Close. The rest are explicit registrations,
	// each with the native stream that covers it.
	roots     []fseventsWatchRoot
	queue     []fseventsDelivery
	collapsed bool
	closed    bool
}

func newPlatformWatcher(root string) (PlatformWatcher, error) {
	root = filepath.Clean(root)
	resolved, err := resolveWatchPath(root)
	if err != nil {
		return nil, fmt.Errorf("resolve FSEvents root: %w", err)
	}
	w := &fseventsPlatformWatcher{
		opening: openingAt(resolved),
		events:  make(chan fsnotify.Event),
		resync:  make(chan struct{}),
		errors:  make(chan error, 1),
		done:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
	}
	sp, err := admitFSEventStream(resolved)
	if err != nil {
		return nil, fmt.Errorf("start FSEvents stream: %w", err)
	}
	w.roots = []fseventsWatchRoot{{logical: root, resolved: resolved, pump: sp}}
	w.wg.Add(1)
	go w.deliver()
	w.startPump(sp)
	return w, nil
}

func admitFSEventStream(resolved string) (*fseventsStreamPump, error) {
	return admitFSEventStreamWith(resolved, (*fsevents.EventStream).Start)
}

func admitFSEventStreamWith(resolved string, start func(*fsevents.EventStream) error) (*fseventsStreamPump, error) {
	cost := 32 + len(strings.Split(resolved, string(os.PathSeparator)))
	lease, ok := descriptors.Process().TryAcquire(descriptors.Watch, cost)
	if !ok {
		return nil, descriptors.ErrCapacity
	}
	stream, err := startFSEventStreamPaths([]string{resolved}, start)
	if err != nil {
		lease.Release()
		descriptors.Process().NoteError(err)
		return nil, err
	}
	return &fseventsStreamPump{
		stream: stream, lease: lease, stop: make(chan struct{}), done: make(chan struct{}),
	}, nil
}

func (w *fseventsPlatformWatcher) startPump(sp *fseventsStreamPump) {
	go w.pump(sp)
	// Flush after starting the pump so registration cannot fill a channel
	// with nobody reading it.
	sp.stream.Flush(true)
}

func (sp *fseventsStreamPump) retire() {
	sp.stream.Stop()
	close(sp.stop)
	<-sp.done
	sp.lease.Release()
}

func startFSEventStreamPaths(paths []string, start func(*fsevents.EventStream) error) (*fsevents.EventStream, error) {
	// Subscribe from now (Resume: false, EventID: 0); callers reconcile the
	// registration window via opening and extended-stream resync signals.
	stream := &fsevents.EventStream{
		Paths: paths, Events: make(chan []fsevents.Event, 128),
		Flags:   fsevents.FileEvents | fsevents.NoDefer | fsevents.WatchRoot,
		Latency: fseventsLatency, Resume: false,
	}
	if err := start(stream); err != nil {
		return nil, err
	}
	// The pump must consume registration events, including real writes and
	// resync flags. A synchronous flush here can wait on a full callback channel
	// before that pump exists; draining it here would instead lose changes.
	return stream, nil
}

func (w *fseventsPlatformWatcher) Add(path string) error {
	w.streamsMu.Lock()
	defer w.streamsMu.Unlock()
	path = filepath.Clean(path)
	resolved, err := resolveWatchPath(path)
	if err != nil {
		return fmt.Errorf("resolve FSEvents watch path: %w", err)
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("FSEvents watcher is closed")
	}
	if w.registration(path) >= 0 {
		w.mu.Unlock()
		return nil
	}
	for _, root := range w.roots {
		if _, covered := relativeToRoot(root.pump.stream.Paths[0], resolved); covered {
			w.roots = append(w.roots, fseventsWatchRoot{logical: path, resolved: resolved, pump: root.pump})
			w.mu.Unlock()
			return nil
		}
	}
	w.mu.Unlock()

	sp, err := admitFSEventStream(resolved)
	if err != nil {
		return fmt.Errorf("extend FSEvents stream: %w", err)
	}
	w.mu.Lock()
	w.roots = append(w.roots, fseventsWatchRoot{logical: path, resolved: resolved, pump: sp})
	w.mu.Unlock()
	w.startPump(sp)
	w.enqueue(fseventsDelivery{resync: true})
	return nil
}

func (w *fseventsPlatformWatcher) registration(path string) int {
	for i, root := range w.roots {
		if i > 0 && root.logical == path {
			return i
		}
	}
	return -1
}

func (w *fseventsPlatformWatcher) Remove(path string) error {
	w.streamsMu.Lock()
	defer w.streamsMu.Unlock()
	w.mu.Lock()
	i := w.registration(filepath.Clean(path))
	if i < 0 {
		w.mu.Unlock()
		return nil
	}
	sp := w.roots[i].pump
	w.roots = slices.Delete(w.roots, i, i+1)
	held := slices.ContainsFunc(w.roots, func(root fseventsWatchRoot) bool { return root.pump == sp })
	w.mu.Unlock()
	if !held {
		sp.retire()
	}
	return nil
}

func (w *fseventsPlatformWatcher) WatchList() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for i, root := range w.roots {
		if i > 0 {
			out = append(out, root.logical)
		}
	}
	slices.Sort(out)
	return out
}

func (w *fseventsPlatformWatcher) HasWatch(path string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.registration(filepath.Clean(path)) >= 0
}

func (w *fseventsPlatformWatcher) EventChannel() <-chan fsnotify.Event { return w.events }
func (w *fseventsPlatformWatcher) ResyncChannel() <-chan struct{}      { return w.resync }
func (w *fseventsPlatformWatcher) ErrorChannel() <-chan error          { return w.errors }

func (w *fseventsPlatformWatcher) Close() error {
	w.once.Do(func() {
		w.streamsMu.Lock()
		w.mu.Lock()
		w.closed = true
		pumps := make(map[*fseventsStreamPump]struct{})
		for _, root := range w.roots {
			if root.pump != nil {
				pumps[root.pump] = struct{}{}
			}
		}
		w.roots = nil
		w.mu.Unlock()
		for sp := range pumps {
			sp.retire()
		}
		close(w.done)
		w.streamsMu.Unlock()
		w.wg.Wait()
		close(w.events)
		close(w.resync)
		close(w.errors)
	})
	return nil
}

func (w *fseventsPlatformWatcher) pump(sp *fseventsStreamPump) {
	defer close(sp.done)
	for {
		select {
		case <-sp.stop:
			return
		case batch, ok := <-sp.stream.Events:
			if !ok {
				return
			}
			w.enqueueBatch(batch)
		}
	}
}

func (w *fseventsPlatformWatcher) enqueue(delivery fseventsDelivery) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if len(w.queue) >= fseventsQueueLimit {
		w.queue = w.queue[:0]
		w.collapsed = true
	}
	if !w.collapsed {
		w.queue = append(w.queue, delivery)
	}
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *fseventsPlatformWatcher) deliver() {
	defer w.wg.Done()
	for {
		delivery, ok := w.nextDelivery()
		if !ok {
			select {
			case <-w.done:
				return
			case <-w.wake:
				continue
			}
		}
		if delivery.resync {
			select {
			case w.resync <- struct{}{}:
			case <-w.done:
				return
			}
		} else {
			select {
			case w.events <- delivery.event:
			case <-w.done:
				return
			}
		}
	}
}

func (w *fseventsPlatformWatcher) nextDelivery() (fseventsDelivery, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.collapsed {
		w.collapsed = false
		return fseventsDelivery{resync: true}, true
	}
	if len(w.queue) > 0 {
		delivery := w.queue[0]
		w.queue = w.queue[1:]
		return delivery, true
	}
	return fseventsDelivery{}, false
}

func (w *fseventsPlatformWatcher) translate(event fsevents.Event) fseventsDelivery {
	w.mu.Lock()
	roots := slices.Clone(w.roots)
	w.mu.Unlock()
	physical := filepath.Clean(event.Path)
	name := physical
	best := -1
	for _, root := range roots {
		if _, ok := relativeToRoot(root.resolved, physical); ok && len(root.resolved) > best {
			best = len(root.resolved)
			if rel, _ := filepath.Rel(root.resolved, physical); rel == "." {
				name = root.logical
			} else {
				name = filepath.Join(root.logical, rel)
			}
		}
	}
	flags := event.Flags
	var op fsnotify.Op
	if flags&fsevents.ItemCreated != 0 {
		op |= fsnotify.Create
	}
	if flags&fsevents.ItemRemoved != 0 {
		op |= fsnotify.Remove
	}
	if flags&fsevents.ItemRenamed != 0 {
		op |= fsnotify.Rename
	}
	if flags&fsevents.ItemModified != 0 {
		op |= fsnotify.Write
	}
	if flags&(fsevents.ItemInodeMetaMod|fsevents.ItemChangeOwner) != 0 {
		op |= fsnotify.Chmod
	}
	return fseventsDelivery{event: fsnotify.Event{Name: name, Op: op}}
}

func resolveWatchPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func relativeToRoot(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	return rel, err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
