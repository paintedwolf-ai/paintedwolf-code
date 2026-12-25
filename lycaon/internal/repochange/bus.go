package repochange

import (
	"context"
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

// delivering reports whether a generation of key, apart from those starting at
// one of except, has yet to reach every observer.
func (s *epochSequence) delivering(key string, except []uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for publication := range s.publishing {
		if publication.root == key && !slices.Contains(except, publication.generation) {
			return true
		}
	}
	return false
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

func (s *epochSequence) finish(key string, epoch Epoch, done chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.publishing, publicationKey{root: key, generation: epoch.Value})
	close(done)
}

// eventBus normalizes, numbers and delivers one stream of change events.
// The shared stream invalidates source caches; the credential stream carries
// catalog-excluded paths only the credential consumer reads.
type eventBus struct {
	name      string
	epochs    epochSequence
	obsMu     sync.RWMutex
	observers map[uint64]Observer
	obsSeq    uint64
}

var (
	sharedBus     = &eventBus{name: "shared"}
	credentialBus = &eventBus{name: "credential"}
)

func (b *eventBus) register(obs Observer) func() {
	if obs == nil {
		return func() {}
	}
	b.obsMu.Lock()
	if b.observers == nil {
		b.observers = make(map[uint64]Observer)
	}
	b.obsSeq++
	id := b.obsSeq
	b.observers[id] = obs
	b.obsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.obsMu.Lock()
			delete(b.observers, id)
			b.obsMu.Unlock()
		})
	}
}

// snapshot returns observers in registration order.
func (b *eventBus) snapshot() []Observer {
	b.obsMu.RLock()
	defer b.obsMu.RUnlock()
	ids := make([]uint64, 0, len(b.observers))
	for id := range b.observers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]Observer, 0, len(ids))
	for _, id := range ids {
		out = append(out, b.observers[id])
	}
	return out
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
		ev.Changes = normalizeWorktreeChanges(dir, ev.Paths, ev.Changes)
		ev.Paths = pathsFromChanges(ev.Changes)
	}
	if ev.Kind == WorktreeChanged && ev.Source == SourceWatcher && len(ev.Changes) > 0 {
		changes := ev.Changes[:0]
		for _, change := range ev.Changes {
			if !privateWatcherNotice(dir, change.Path) {
				changes = append(changes, change)
			}
		}
		if len(changes) == 0 {
			return
		}
		ev.Changes = changes
		ev.Paths = pathsFromChanges(changes)
	}
	pubStarted := time.Now()
	pubSeq := publicationSeq.Add(1)
	if ev.WorktreeEpoch == 0 || ev.EpochBootID == "" {
		root := physicalDir(dir)
		done := make(chan struct{})
		epoch := b.epochs.begin(root, done)
		defer b.epochs.finish(root, epoch, done)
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
	for _, fn := range b.snapshot() {
		fn(ctx, ev)
	}
	logPublicationEvent(ctx, b.name, ev, pubSeq, pubStarted)
}
