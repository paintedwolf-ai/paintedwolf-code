package repochange

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

// epochBoot distinguishes generations created by different host processes.
var epochBoot = uuid.NewString()

// epochSequence numbers one stream's generations per physical root and tracks
// the publication still delivering each generation.
type epochSequence struct {
	mu         sync.Mutex
	byDir      map[string]uint64
	publishing map[publicationKey]chan struct{}
}

func (s *epochSequence) advance(key string) Epoch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.advanceLocked(key)
}

func (s *epochSequence) advanceLocked(key string) Epoch {
	if s.byDir == nil {
		s.byDir = map[string]uint64{}
	}
	s.byDir[key]++
	return Epoch{BootID: epochBoot, Value: s.byDir[key]}
}

// current returns key's generation, initializing a clean root at one.
func (s *epochSequence) current(key string) Epoch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byDir == nil {
		s.byDir = map[string]uint64{}
	}
	if s.byDir[key] == 0 {
		s.byDir[key] = 1
	}
	return Epoch{BootID: epochBoot, Value: s.byDir[key]}
}

// publicationAfter returns the completion channel of the publication carrying
// the generation immediately after prior, or nil when none is in flight.
func (s *epochSequence) publicationAfter(key string, prior Epoch) <-chan struct{} {
	if key == "" || prior.BootID != epochBoot {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publishing[publicationKey{root: key, generation: prior.Value + 1}]
}

// delivery returns the end of one running delivery for key, apart from those
// starting at one of except, or nil when none is running.
func (s *epochSequence) delivery(key string, except []uint64) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	for publication, done := range s.publishing {
		if publication.root == key && !slices.Contains(except, publication.generation) {
			return done
		}
	}
	return nil
}

func (s *epochSequence) begin(key string, done chan struct{}) Epoch {
	s.mu.Lock()
	defer s.mu.Unlock()
	epoch := s.advanceLocked(key)
	if s.publishing == nil {
		s.publishing = map[publicationKey]chan struct{}{}
	}
	s.publishing[publicationKey{root: key, generation: epoch.Value}] = done
	return epoch
}

func (s *epochSequence) finish(key string, epoch Epoch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.publishing, publicationKey{root: key, generation: epoch.Value})
}

// observerList holds callbacks in registration order.
type observerList[T any] struct {
	mu   sync.RWMutex
	byID map[uint64]T
	seq  uint64
}

func (l *observerList[T]) add(observer T) func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byID == nil {
		l.byID = make(map[uint64]T)
	}
	l.seq++
	id := l.seq
	l.byID[id] = observer
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.byID, id)
	})
}

func (l *observerList[T]) snapshot() []T {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]T, 0, len(l.byID))
	for _, id := range slices.Sorted(maps.Keys(l.byID)) {
		out = append(out, l.byID[id])
	}
	return out
}

// eventBus normalizes, numbers and delivers one stream of change events.
// The shared stream invalidates source caches; the credential stream carries
// catalog-excluded paths only the credential consumer reads.
type eventBus struct {
	name      string
	epochs    epochSequence
	observers observerList[Observer]
	// delivered hears the end of each delivery, after every observer.
	delivered observerList[func(root string)]
}

var (
	sharedBus     = &eventBus{name: "shared"}
	credentialBus = &eventBus{name: "credential"}
)

func (b *eventBus) register(obs Observer) func() {
	if obs == nil {
		return func() {}
	}
	return b.observers.add(obs)
}

// finish ends the delivery that began at epoch. Whoever waits for done finds
// the listeners told.
func (b *eventBus) finish(dir, key string, epoch Epoch, done chan struct{}) {
	b.epochs.finish(key, epoch)
	for _, fn := range b.delivered.snapshot() {
		fn(dir)
	}
	close(done)
}

// notify publishes ev, assigning the next generation when the producer did
// not reserve one.
func (b *eventBus) notify(ctx context.Context, ev Event) {
	if ev.ProjectDir == "" || ev.Kind == 0 {
		return
	}
	dir := canonicalDir(ev.ProjectDir)
	if dir == "" {
		return
	}
	ev.ProjectDir = dir
	if ev.Kind == WorktreeChanged {
		reported := normalizeWorktreeChanges(dir, ev.Paths, ev.Changes, ev.Source)
		if len(reported) > 0 {
			ev.Source = ""
		}
		ev.Changes = make([]WorktreeChange, 0, len(reported))
		for _, change := range reported {
			if change.Source != SourceWatcher || !privateWatcherNotice(dir, change.Path) {
				ev.Changes = append(ev.Changes, change)
			}
		}
		if len(reported) > 0 && len(ev.Changes) == 0 {
			return
		}
		ev.Paths = pathsFromChanges(ev.Changes)
	}
	pubStarted := time.Now()
	pubSeq := publicationSeq.Add(1)
	if ev.WorktreeEpoch == 0 || ev.EpochBootID == "" {
		root := physicalDir(dir)
		done := make(chan struct{})
		epoch := b.epochs.begin(root, done)
		defer b.finish(dir, root, epoch, done)
		ev.FirstWorktreeEpoch = epoch.Value
		ev.WorktreeEpoch = epoch.Value
		ev.EpochBootID = epoch.BootID
	} else if ev.FirstWorktreeEpoch == 0 {
		ev.FirstWorktreeEpoch = ev.WorktreeEpoch
	}
	// Opening provenance survives only on a pure opening resync.
	if _, ok := ev.PureOpening(); !ok {
		ev.Opening = OpeningProvenance{}
	}
	for _, fn := range b.observers.snapshot() {
		fn(ctx, ev)
	}
	logPublicationEvent(ctx, b.name, ev, pubSeq, pubStarted)
}
