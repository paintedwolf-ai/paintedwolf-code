//go:build !darwin || !cgo

package repochange

import (
	"errors"
	"github.com/lycaon/lycaon/internal/descriptors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
)

// rootEventBuffer bounds how far one root may lag the shared stream before its
// dropped events become an overflow resync instead of stalling other roots.
const rootEventBuffer = 1024

// rootErrorBuffer holds pending stream errors; every one resyncs the root, so a
// full buffer already guarantees the root will rescan.
const rootErrorBuffer = 4

// sharedFsnotify is the process's one fsnotify stream. inotify caps instances
// per user (fs.inotify.max_user_instances, commonly 128) across every process,
// while the registration budget bounds directory watches, so a root costs
// registrations rather than an instance.
var sharedFsnotify = &fsnotifyMux{}

type watchLoss struct {
	path  string
	regID uint64
}

type backendEvent struct {
	event fsnotify.Event
	regID uint64
}

type backendStream interface {
	Add(path string) (uint64, error)
	Remove(path string) error
	Has(path string) bool
	WatchList() []string
	Close() error
	Events() <-chan backendEvent
	Errors() <-chan error
	Lost() <-chan watchLoss
}

var errWatchLost = errors.New("backend watch registration lost")

type fsnotifyMux struct {
	// ops serializes stream registration and lifetime. It is never held by
	// dispatch, which the backend may wait on while holding its own lock.
	ops sync.Mutex
	// mu guards routing; dispatch takes only mu.
	mu    sync.Mutex
	lease *descriptors.Lease
	fw    backendStream
	roots map[*fsnotifyPlatformWatcher]struct{}
	// routes maps each path the stream reports to the roots registered on it
	// and the spelling each root registered.
	routes map[string]map[*fsnotifyPlatformWatcher]string
	// sentinelDir/sentinelStream/sentinels implement FIFO Flush barriers on
	// the shared inotify fd without writing into any user tree.
	sentinelDir    string
	sentinelStream string
	sentinelSeq    uint64
	sentinels      map[string]chan SettleStatus
	// routeReg records the active backend registration ID for each stream path
	// so delayed losses from an older registration cannot harm a fresh rebind.
	routeReg map[string]uint64
}

// fsnotifyPlatformWatcher is one root's view of the shared stream. Event names
// use the root's own spelling of each registered directory.
type fsnotifyPlatformWatcher struct {
	mux    *fsnotifyMux
	events chan fsnotify.Event
	errors chan error
	resync chan struct{}
	// streamPaths maps each registered path to the path the stream reports
	// for it; guarded by mux.mu.
	streamPaths map[string]string
	// closed is written under mux.ops and mux.mu, so either lock reads it.
	closed bool
}

func newPlatformWatcher(string) (platformWatcher, error) { return sharedFsnotify.subscribe() }

func (m *fsnotifyMux) subscribe() (*fsnotifyPlatformWatcher, error) {
	m.ops.Lock()
	defer m.ops.Unlock()
	if m.fw == nil {
		lease, ok := descriptors.Process().TryAcquire(descriptors.Watch, 4)
		if !ok {
			return nil, descriptors.ErrCapacity
		}
		fw, err := newBackendStream()
		if err != nil {
			lease.Release()
			descriptors.Process().NoteError(err)
			return nil, err
		}
		m.lease = lease
		m.mu.Lock()
		m.fw = fw
		m.roots = map[*fsnotifyPlatformWatcher]struct{}{}
		m.routes = map[string]map[*fsnotifyPlatformWatcher]string{}
		m.routeReg = map[string]uint64{}
		m.mu.Unlock()
		go m.dispatch(fw)
	}
	w := &fsnotifyPlatformWatcher{
		mux:         m,
		events:      make(chan fsnotify.Event, rootEventBuffer),
		errors:      make(chan error, rootErrorBuffer),
		resync:      make(chan struct{}),
		streamPaths: map[string]string{},
	}
	m.mu.Lock()
	m.roots[w] = struct{}{}
	m.mu.Unlock()
	return w, nil
}

// streamPath is the spelling the stream reports for a directory. inotify names
// events after the first path that registered an inode, so registering the
// resolved path keeps one spelling per directory whichever root aliases it.
func streamPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return resolved
}

func (w *fsnotifyPlatformWatcher) Add(path string) error {
	m := w.mux
	m.ops.Lock()
	defer m.ops.Unlock()
	if w.closed {
		return fsnotify.ErrClosed
	}
	stream := streamPath(path)
	regID, err := m.fw.Add(stream)
	if err != nil {
		return err
	}
	m.mu.Lock()
	// A path whose link now resolves elsewhere moves to the new target.
	previous, moved := w.streamPaths[path]
	moved = moved && previous != stream
	released := moved && m.unrouteLocked(w, path, previous)
	w.streamPaths[path] = stream
	if m.routes[stream] == nil {
		m.routes[stream] = map[*fsnotifyPlatformWatcher]string{}
	}
	m.routes[stream][w] = path
	m.routeReg[stream] = regID
	m.mu.Unlock()
	if released {
		_ = m.fw.Remove(previous)
	}
	return nil
}

type anchoredBackendStream interface {
	AddAt(logicalPath string, dir *os.File) (uint64, error)
}

// AddAnchored installs a watch bound to the open root-confined directory handle
// without resolving path through the filesystem. Backends that do not support
// fd-bound registration fail explicitly rather than falling back to path Add.
func (w *fsnotifyPlatformWatcher) AddAnchored(path string, dir *os.File) (bool, error) {
	m := w.mux
	m.ops.Lock()
	defer m.ops.Unlock()
	if w.closed {
		return false, fsnotify.ErrClosed
	}
	anchored, ok := m.fw.(anchoredBackendStream)
	if !ok {
		return false, errAnchoredWatchUnsupported
	}
	stream := filepath.Clean(path)
	regID, err := anchored.AddAt(stream, dir)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	previous, moved := w.streamPaths[path]
	moved = moved && previous != stream
	released := moved && m.unrouteLocked(w, path, previous)
	prevReg := m.routeReg[stream]
	replaced := moved || (prevReg != 0 && prevReg != regID)
	w.streamPaths[path] = stream
	if m.routes[stream] == nil {
		m.routes[stream] = map[*fsnotifyPlatformWatcher]string{}
	}
	m.routes[stream][w] = path
	m.routeReg[stream] = regID
	m.mu.Unlock()
	if released {
		_ = m.fw.Remove(previous)
	}
	return replaced, nil
}

func (w *fsnotifyPlatformWatcher) Remove(path string) error {
	m := w.mux
	m.ops.Lock()
	defer m.ops.Unlock()
	m.mu.Lock()
	stream, ok := w.streamPaths[path]
	if !ok {
		m.mu.Unlock()
		return fsnotify.ErrNonExistentWatch
	}
	delete(w.streamPaths, path)
	released := m.unrouteLocked(w, path, stream)
	m.mu.Unlock()
	if !released {
		return nil
	}
	return m.fw.Remove(stream)
}

// unrouteLocked drops one root's route and reports whether no root still
// listens on the stream path.
func (m *fsnotifyMux) unrouteLocked(w *fsnotifyPlatformWatcher, path, stream string) bool {
	listeners := m.routes[stream]
	if listeners[w] == path {
		delete(listeners, w)
	}
	if len(listeners) > 0 {
		return false
	}
	delete(m.routes, stream)
	delete(m.routeReg, stream)
	return true
}

// Close releases the root's registrations; the last root closes the stream.
func (w *fsnotifyPlatformWatcher) Close() error {
	m := w.mux
	m.ops.Lock()
	defer m.ops.Unlock()
	if w.closed {
		return nil
	}
	// Flush and HasWatch read closed under mu alone; Add, Remove and
	// ensureSentinel read it under ops. Writing under both serves each.
	m.mu.Lock()
	w.closed = true
	var released []string
	for path, stream := range w.streamPaths {
		if m.unrouteLocked(w, path, stream) {
			released = append(released, stream)
		}
	}
	w.streamPaths = nil
	delete(m.roots, w)
	fw := m.fw
	last := len(m.roots) == 0
	var sentinelDir string
	if last {
		sentinelDir = m.sentinelDir
		m.interruptSentinelsLocked(SettleUnsettled)
		m.fw, m.roots, m.routes, m.routeReg = nil, nil, nil, nil
		m.sentinelDir, m.sentinelStream, m.sentinels = "", "", nil
	}
	m.mu.Unlock()
	if last {
		err := fw.Close()
		m.lease.Release()
		m.lease = nil
		if sentinelDir != "" {
			_ = os.RemoveAll(sentinelDir)
		}
		return err
	}
	var errs []error
	for _, stream := range released {
		// The kernel drops a watch when its directory is deleted.
		if err := fw.Remove(stream); err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (w *fsnotifyPlatformWatcher) WatchList() []string {
	w.mux.mu.Lock()
	defer w.mux.mu.Unlock()
	out := make([]string, 0, len(w.streamPaths))
	for path := range w.streamPaths {
		out = append(out, path)
	}
	return out
}

// HasWatch reports in O(1) with zero allocations whether the underlying
// backend stream still holds a live watch registration for path.
func (w *fsnotifyPlatformWatcher) HasWatch(path string) bool {
	m := w.mux
	m.mu.Lock()
	if w.closed || m.fw == nil {
		m.mu.Unlock()
		return false
	}
	stream, ok := w.streamPaths[path]
	fw := m.fw
	m.mu.Unlock()
	if !ok {
		return false
	}
	return fw.Has(stream)
}

func (w *fsnotifyPlatformWatcher) EventChannel() <-chan fsnotify.Event { return w.events }
func (w *fsnotifyPlatformWatcher) ResyncChannel() <-chan struct{}      { return w.resync }
func (w *fsnotifyPlatformWatcher) ErrorChannel() <-chan error          { return w.errors }

// dispatch routes one stream until it closes. It never blocks on a root: a
// root that cannot keep up loses events and receives an overflow, which its
// loop closes with a resync exactly as it would a kernel queue overflow.
func (m *fsnotifyMux) dispatch(fw backendStream) {
	events, errs, lost := fw.Events(), fw.Errors(), fw.Lost()
	for events != nil || errs != nil || lost != nil {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			m.route(fw, ev)
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			m.broadcast(fw, err)
		case loss, ok := <-lost:
			if !ok {
				lost = nil
				continue
			}
			m.handleLost(fw, loss)
		}
	}
}

// handleLost delivers a root-scoped watch-loss error only when the loss matches
// the stream path's active registration ID, so a delayed loss from an older
// registration never harms a fresh rebind or unrelated surviving roots.
func (m *fsnotifyMux) handleLost(fw backendStream, loss watchLoss) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fw != fw {
		return
	}
	if loss.path == m.sentinelStream {
		m.interruptSentinelsLocked(SettleUnproven)
		return
	}
	if currentReg, ok := m.routeReg[loss.path]; !ok || currentReg != loss.regID {
		return
	}
	listeners := m.routes[loss.path]
	for w, path := range listeners {
		delete(w.streamPaths, path)
		w.sendError(errWatchLost)
	}
	delete(m.routes, loss.path)
	delete(m.routeReg, loss.path)
}

// route delivers an event to every root registered on the event's directory or
// on the named path itself, renamed into that root's spelling.
func (m *fsnotifyMux) route(fw backendStream, be backendEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fw != fw {
		return
	}
	ev := be.event
	if m.handleSentinelEventLocked(ev.Name) {
		return
	}
	delivered := map[*fsnotifyPlatformWatcher]struct{}{}
	for _, stream := range []string{filepath.Dir(ev.Name), ev.Name} {
		if be.regID != 0 {
			if currentReg, ok := m.routeReg[stream]; !ok || currentReg != be.regID {
				continue
			}
		}
		for w, path := range m.routes[stream] {
			if _, ok := delivered[w]; ok {
				continue
			}
			delivered[w] = struct{}{}
			renamed := ev
			renamed.Name = path + strings.TrimPrefix(ev.Name, stream)
			select {
			case w.events <- renamed:
			default:
				w.sendError(fsnotify.ErrEventOverflow)
			}
		}
	}
}

// broadcast reports a stream error to every root: a dropped kernel queue or a
// failed stream may have hidden any root's writes.
func (m *fsnotifyMux) broadcast(fw backendStream, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fw != fw {
		return
	}
	m.interruptSentinelsLocked(SettleUnproven)
	for w := range m.roots {
		w.sendError(err)
	}
}

func (w *fsnotifyPlatformWatcher) sendError(err error) {
	select {
	case w.errors <- err:
	default:
	}
}
