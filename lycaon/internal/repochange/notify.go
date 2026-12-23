// Package repochange broadcasts repository mutations to cache observers.
package repochange

import (
	"context"
	"path/filepath"
	"slices"
	"sync"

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

type Event struct {
	// ProjectDir is the repo root (absolute) whose state changed.
	ProjectDir string
	Kind       Kind
	// Paths are the changed paths for WorktreeChanged; empty for HeadMoved.
	Paths []string
	// Changes classifies WorktreeChanged paths from structured producer facts.
	Changes []WorktreeChange
	// Source is who reported an event that names no changes. A producer may
	// state it here for all its changes; delivery then moves it onto each
	// change, because one delivered event can join several producers.
	Source Source
	// FirstWorktreeEpoch is the earliest generation coalesced into this event;
	// zero means a single-generation event at WorktreeEpoch.
	FirstWorktreeEpoch uint64
	// WorktreeEpoch is the root generation after this event was accepted.
	WorktreeEpoch uint64
	// EpochBootID distinguishes generations created by different host processes.
	EpochBootID string
	// OpenedEpoch, on a resync that reports only a watch opening, is the
	// generation from which that watch delivers every change; zero otherwise.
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

// WorktreeChange is one path as one source reported it. A path two sources
// reported appears once for each.
type WorktreeChange struct {
	Path   string
	Kind   WorktreeChangeKind
	Source Source
}

// Sources lists each distinct source that reported part of ev.
func (ev Event) Sources() []Source {
	if ev.Source != "" {
		return []Source{ev.Source}
	}
	var sources []Source
	for _, change := range ev.Changes {
		if change.Source != "" && !slices.Contains(sources, change.Source) {
			sources = append(sources, change.Source)
		}
	}
	slices.Sort(sources)
	return sources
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
	if ev.OpenedEpoch != 0 {
		through.Value = ev.OpenedEpoch
	}
	changes := normalizeWorktreeChanges(canonicalDir(ev.ProjectDir), ev.Paths, ev.Changes, ev.Source)
	if len(changes) == 0 {
		return StructuralPathSet{Full: true, Through: through}
	}
	structural := make([]WorktreeChange, 0, len(changes))
	for _, change := range changes {
		switch change.Kind {
		case WorktreeChangeContent:
			continue
		case WorktreeChangeResync:
			return StructuralPathSet{Full: true, Through: through}
		default:
			structural = append(structural, change)
		}
	}
	return StructuralPathSet{Paths: pathsFromChanges(structural), Through: through}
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
		reported := normalizeWorktreeChanges(dir, ev.Paths, ev.Changes, ev.Source)
		if len(reported) > 0 {
			ev.Source = ""
		}
		ev.Changes = make([]WorktreeChange, 0, len(reported))
		for _, change := range reported {
			if change.Source != SourceWatcher || !IsPrivatePath(filepath.Join(dir, change.Path)) {
				ev.Changes = append(ev.Changes, change)
			}
		}
		if len(reported) > 0 && len(ev.Changes) == 0 {
			return
		}
		ev.Paths = pathsFromChanges(ev.Changes)
	}
	if ev.WorktreeEpoch == 0 || ev.EpochBootID == "" {
		root := physicalDir(dir)
		done := make(chan struct{})
		epoch := beginPublication(root, done)
		defer finishPublication(root, epoch, done)
		ev.FirstWorktreeEpoch = epoch.Value
		ev.WorktreeEpoch = epoch.Value
		ev.EpochBootID = epoch.BootID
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
}

// reportedPath identifies one source's report of one path.
type reportedPath struct {
	path   string
	source Source
}

// normalizeWorktreeChanges merges repeated reports of a path by one source.
// source names the producer of changes that carry none, and of paths.
func normalizeWorktreeChanges(dir string, paths []string, changes []WorktreeChange, source Source) []WorktreeChange {
	kinds := make(map[reportedPath]WorktreeChangeKind, len(paths)+len(changes))
	order := make([]reportedPath, 0, len(paths)+len(changes))
	classified := make(map[string]struct{}, len(changes))
	remember := func(path string, kind WorktreeChangeKind, source Source) {
		if path == "" {
			return
		}
		key := reportedPath{path: path, source: source}
		previous, found := kinds[key]
		if !found {
			order = append(order, key)
			kinds[key] = kind
			return
		}
		kinds[key] = mergeWorktreeChangeKind(previous, kind)
	}
	for _, change := range changes {
		path := normalizePathForRoot(dir, change.Path)
		classified[path] = struct{}{}
		if change.Source == "" {
			change.Source = source
		}
		remember(path, change.Kind, change.Source)
	}
	for _, path := range paths {
		normalized := normalizePathForRoot(dir, path)
		if _, found := classified[normalized]; !found {
			remember(normalized, WorktreeChangeUnknown, source)
		}
	}
	result := make([]WorktreeChange, 0, len(order))
	for _, key := range order {
		result = append(result, WorktreeChange{Path: key.path, Kind: kinds[key], Source: key.source})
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

// pathsFromChanges names each changed path once.
func pathsFromChanges(changes []WorktreeChange) []string {
	paths := make([]string, 0, len(changes))
	seen := make(map[string]struct{}, len(changes))
	for _, change := range changes {
		if _, found := seen[change.Path]; found {
			continue
		}
		seen[change.Path] = struct{}{}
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

// CurrentEpoch returns the current generation, initializing a clean root at one.
func CurrentEpoch(root string) Epoch {
	root = physicalDir(root)
	epochMu.Lock()
	defer epochMu.Unlock()
	if epochByDir[root] == 0 {
		epochByDir[root] = 1
	}
	return Epoch{BootID: epochBoot, Value: epochByDir[root]}
}

// EpochCurrent reports whether root still has the supplied generation.
func EpochCurrent(root string, epoch Epoch) bool { return CurrentEpoch(root) == epoch }
