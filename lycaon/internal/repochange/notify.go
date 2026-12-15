// Package repochange broadcasts repository mutations to cache observers.
package repochange

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Kind selects which cache projections become stale.
type Kind int

const (
	// HeadMoved means a commit landed — committed history changed.
	HeadMoved Kind = iota + 1
	// WorktreeChanged means files changed in the working tree.
	WorktreeChanged
	// IndexChanged invalidates status without asserting a source or HEAD change.
	IndexChanged
)

// ProducerCause is a bounded diagnostic enum identifying where a change signal originated.
// It is strictly diagnostic and never authorizes skipping a required scan.
type ProducerCause string

const (
	CauseUnknown          ProducerCause = "unknown"
	CauseOpeningBind      ProducerCause = "opening_bind"
	CauseCoverageResync   ProducerCause = "coverage_resync"
	CauseMutationResync   ProducerCause = "mutation_resync"
	CauseWatcherOverflow  ProducerCause = "watcher_overflow"
	CauseWatcherDrop      ProducerCause = "watcher_drop"
	CauseWatcherResync    ProducerCause = "watcher_resync"
	CauseDebounceCollapse ProducerCause = "debounce_collapse"
	CauseWatcherEvent     ProducerCause = "watcher_event"
	CauseMutationEvent    ProducerCause = "mutation_event"
	CauseGitHostEvent     ProducerCause = "git_host_event"
	CauseTTLEvent         ProducerCause = "ttl_event"
	CauseMixed            ProducerCause = "mixed"
)

func mergeProducerCause(existing, incoming ProducerCause) ProducerCause {
	if incoming == "" {
		return existing
	}
	if existing == "" || existing == incoming {
		return incoming
	}
	return CauseMixed
}

func defaultProducerCause(source Source, changes []WorktreeChange) ProducerCause {
	hasResync := false
	for _, ch := range changes {
		if ch.Kind == WorktreeChangeResync {
			hasResync = true
			break
		}
	}
	switch source {
	case SourceWatcher:
		if hasResync {
			return CauseWatcherResync
		}
		return CauseWatcherEvent
	case SourceMutation:
		if hasResync {
			return CauseMutationResync
		}
		return CauseMutationEvent
	case SourceGitHost:
		return CauseGitHostEvent
	case SourceTTL:
		return CauseTTLEvent
	default:
		return CauseUnknown
	}
}

type Event struct {
	// ProjectDir is the repo root (absolute) whose state changed.
	ProjectDir string
	Kind       Kind
	// Paths are the changed paths for WorktreeChanged; empty for HeadMoved.
	Paths []string
	// Changes classifies WorktreeChanged paths from structured producer facts.
	Changes []WorktreeChange
	// Source is who produced the signal (mutation|watcher|git_host|ttl).
	Source Source
	// ProducerCause is a bounded diagnostic origin tag for this event.
	ProducerCause ProducerCause
	// DebounceCollapsed reports that the debouncer hit its per-flush path cap and collapsed to a root resync.
	DebounceCollapsed bool
	// FirstWorktreeEpoch is the earliest generation coalesced into this event;
	// zero means a single-generation event at WorktreeEpoch.
	FirstWorktreeEpoch uint64
	// WorktreeEpoch is the root generation after this event was accepted.
	WorktreeEpoch uint64
	// EpochBootID distinguishes generations created by different host processes.
	EpochBootID string
	// Opening, on a resync that reports solely a watch opening, carries the
	// typed watcher incarnation, boot ID, and reserved opening cut. Merging a
	// real resync or losing provenance clears it.
	Opening OpeningProvenance
	// OpenedEpoch mirrors Opening.Epoch.Value for logging and legacy readers;
	// a numeric OpenedEpoch alone is insufficient to suppress a resync.
	OpenedEpoch uint64
}

// WorktreeChangeKind distinguishes content edits from membership changes.
type WorktreeChangeKind int

const (
	WorktreeChangeUnknown WorktreeChangeKind = iota
	WorktreeChangeContent
	WorktreeChangeStructural
	WorktreeChangeResync
)

type WorktreeChange struct {
	Path string
	Kind WorktreeChangeKind
}

type StructuralPathSet struct {
	Paths []string
	Full  bool
	// Through is the root generation that accepted the changes; zero when the
	// producer did not say.
	Through Epoch
}

func StructuralPaths(ev Event) StructuralPathSet {
	if ev.Kind != WorktreeChanged {
		return StructuralPathSet{}
	}
	through := Epoch{BootID: ev.EpochBootID, Value: ev.WorktreeEpoch}
	if opening, ok := ev.PureOpening(); ok {
		through = opening.Epoch
	} else if ev.OpenedEpoch != 0 {
		through.Value = ev.OpenedEpoch
	}
	changes := normalizeWorktreeChanges(canonicalDir(ev.ProjectDir), ev.Paths, ev.Changes)
	if len(changes) == 0 {
		return StructuralPathSet{Full: true, Through: through}
	}
	paths := make([]string, 0, len(changes))
	for _, change := range changes {
		switch change.Kind {
		case WorktreeChangeContent:
			continue
		case WorktreeChangeResync:
			return StructuralPathSet{Full: true, Through: through}
		default:
			paths = append(paths, change.Path)
		}
	}
	return StructuralPathSet{Paths: paths, Through: through}
}

// Epoch is one process-monotonic worktree generation.
type Epoch struct {
	BootID string
	Value  uint64
}

// Observer runs synchronously on the producer's path after a change lands.
type Observer func(ctx context.Context, ev Event)

var (
	mu          sync.RWMutex
	observers   map[uint64]Observer
	observerSeq uint64
	epochMu     sync.Mutex
	epochBoot   = uuid.NewString()
	epochByDir  = map[string]uint64{}
	publishing  = map[publicationKey]chan struct{}{}
)

func RegisterObserver(obs Observer) func() {
	if obs == nil {
		return func() {}
	}
	mu.Lock()
	if observers == nil {
		observers = make(map[uint64]Observer)
	}
	observerSeq++
	id := observerSeq
	observers[id] = obs
	mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			delete(observers, id)
			mu.Unlock()
		})
	}
}

func Notify(ctx context.Context, ev Event) {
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
			if !IsPrivatePath(filepath.Join(dir, change.Path)) {
				changes = append(changes, change)
			}
		}
		if len(changes) == 0 {
			return
		}
		ev.Changes = changes
		ev.Paths = pathsFromChanges(changes)
	}
	if ev.DebounceCollapsed {
		ev.Opening = OpeningProvenance{}
		ev.OpenedEpoch = 0
	} else if ev.Opening.Valid() {
		if ev.OpenedEpoch == 0 {
			ev.OpenedEpoch = ev.Opening.Epoch.Value
		}
		if _, ok := ev.PureOpening(); !ok && ev.EpochBootID != "" {
			ev.Opening = OpeningProvenance{}
			ev.OpenedEpoch = 0
		}
	}
	pubStarted := time.Now()
	pubSeq := publicationSeq.Add(1)
	if ev.WorktreeEpoch == 0 || ev.EpochBootID == "" {
		root := physicalDir(dir)
		done := make(chan struct{})
		epoch := beginPublication(root, done)
		defer finishPublication(root, epoch, done)
		ev.FirstWorktreeEpoch = epoch.Value
		ev.WorktreeEpoch = epoch.Value
		ev.EpochBootID = epoch.BootID
		if ev.Opening.Valid() {
			if _, ok := ev.PureOpening(); !ok {
				ev.Opening = OpeningProvenance{}
				ev.OpenedEpoch = 0
			}
		}
	} else if ev.FirstWorktreeEpoch == 0 {
		ev.FirstWorktreeEpoch = ev.WorktreeEpoch
	}
	mu.RLock()
	snapshot := make([]Observer, 0, len(observers))
	for _, observer := range observers {
		snapshot = append(snapshot, observer)
	}
	mu.RUnlock()
	for _, fn := range snapshot {
		fn(ctx, ev)
	}
	logPublicationEvent(ctx, ev, pubSeq, pubStarted)
}

func normalizeWorktreeChanges(dir string, paths []string, changes []WorktreeChange) []WorktreeChange {
	byPath := make(map[string]WorktreeChangeKind, len(paths)+len(changes))
	order := make([]string, 0, len(paths)+len(changes))
	remember := func(path string, kind WorktreeChangeKind) {
		path = normalizePathForRoot(dir, path)
		if path == "" {
			return
		}
		if previous, found := byPath[path]; found {
			byPath[path] = mergeWorktreeChangeKind(previous, kind)
			return
		}
		order = append(order, path)
		byPath[path] = kind
	}
	for _, change := range changes {
		remember(change.Path, change.Kind)
	}
	for _, path := range paths {
		normalized := normalizePathForRoot(dir, path)
		if _, found := byPath[normalized]; !found {
			remember(normalized, WorktreeChangeUnknown)
		}
	}
	result := make([]WorktreeChange, 0, len(order))
	for _, path := range order {
		result = append(result, WorktreeChange{Path: path, Kind: byPath[path]})
	}
	return result
}

func normalizePathForRoot(dir, path string) string {
	if path == "" {
		return ""
	}
	if dir != "" && filepath.IsAbs(path) {
		if rel, ok := relWithinRoot(dir, filepath.Clean(path)); ok {
			return rel
		}
		physDir, physPath := physicalDir(dir), physicalDir(path)
		if physDir != "" && physPath != "" {
			if rel, ok := relWithinRoot(physDir, physPath); ok {
				return rel
			}
		}
	}
	return filepath.ToSlash(path)
}

func relWithinRoot(root, cand string) (string, bool) {
	if root == cand {
		return ".", true
	}
	rel, err := filepath.Rel(root, cand)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func pathsFromChanges(changes []WorktreeChange) []string {
	paths := make([]string, 0, len(changes))
	for _, change := range changes {
		paths = append(paths, change.Path)
	}
	return paths
}

func mergeWorktreeChangeKind(left, right WorktreeChangeKind) WorktreeChangeKind {
	if left == WorktreeChangeResync || right == WorktreeChangeResync {
		return WorktreeChangeResync
	}
	if left == WorktreeChangeUnknown || right == WorktreeChangeUnknown {
		return WorktreeChangeUnknown
	}
	if left == WorktreeChangeStructural || right == WorktreeChangeStructural {
		return WorktreeChangeStructural
	}
	if left == WorktreeChangeContent || right == WorktreeChangeContent {
		return WorktreeChangeContent
	}
	return WorktreeChangeUnknown
}

// Advance marks root dirty immediately and returns its new generation.
func Advance(root string) Epoch {
	root = physicalDir(root)
	epochMu.Lock()
	defer epochMu.Unlock()
	return advance(root)
}

// advance requires epochMu and a physical root.
func advance(root string) Epoch {
	epochByDir[root]++
	return Epoch{BootID: epochBoot, Value: epochByDir[root]}
}

// PhysicalKey resolves dir to its canonical physical directory key outside
// caller locks so lock-held epoch/debouncer comparisons avoid filesystem I/O.
func PhysicalKey(dir string) string {
	return physicalDir(dir)
}

// CurrentEpoch returns the current generation, initializing a clean root at one.
func CurrentEpoch(root string) Epoch {
	return CurrentEpochByKey(physicalDir(root))
}

// CurrentEpochByKey returns the current generation for a pre-resolved physical
// key without performing filesystem canonicalization.
func CurrentEpochByKey(key string) Epoch {
	epochMu.Lock()
	defer epochMu.Unlock()
	if epochByDir[key] == 0 {
		epochByDir[key] = 1
	}
	return Epoch{BootID: epochBoot, Value: epochByDir[key]}
}

// EpochCurrent reports whether root still has the supplied generation.
func EpochCurrent(root string, epoch Epoch) bool { return CurrentEpoch(root) == epoch }

// EpochCurrentByKey reports whether a pre-resolved physical key still has the
// supplied generation without performing filesystem canonicalization.
func EpochCurrentByKey(key string, epoch Epoch) bool {
	return key != "" && CurrentEpochByKey(key) == epoch
}
