// Package repochange broadcasts repository mutations to cache observers.
package repochange

import (
	"context"
	"path/filepath"
	"slices"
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

// ProducerCause is why the host asked for a resync that no single report names.
// It is diagnostic and never authorizes skipping a required scan.
type ProducerCause string

const (
	CauseOpeningBind     ProducerCause = "opening_bind"
	CauseCoverageResync  ProducerCause = "coverage_resync"
	CauseWatcherOverflow ProducerCause = "watcher_overflow"
	CauseWatcherDrop     ProducerCause = "watcher_drop"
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
	// ProducerCause is set only where the sources of the changes cannot say
	// where the event comes from; Producer answers for every event.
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

// Producer names where a worktree change comes from, for diagnostics.
type Producer string

const (
	ProducerUnknown          Producer = "unknown"
	ProducerMixed            Producer = "mixed"
	ProducerDebounceCollapse Producer = "debounce_collapse"
	ProducerOpeningBind               = Producer(CauseOpeningBind)
	ProducerCoverageResync            = Producer(CauseCoverageResync)
	ProducerWatcherOverflow           = Producer(CauseWatcherOverflow)
	ProducerWatcherDrop               = Producer(CauseWatcherDrop)
	ProducerWatcherEvent     Producer = "watcher_event"
	ProducerWatcherResync    Producer = "watcher_resync"
	ProducerMutationEvent    Producer = "mutation_event"
	ProducerMutationResync   Producer = "mutation_resync"
	ProducerGitHostEvent     Producer = "git_host_event"
)

func (ev Event) Producer() Producer {
	if ev.DebounceCollapsed {
		return ProducerDebounceCollapse
	}
	if ev.ProducerCause != "" {
		return Producer(ev.ProducerCause)
	}
	sources := ev.Sources()
	if len(sources) > 1 {
		return ProducerMixed
	}
	if len(sources) == 0 {
		return ProducerUnknown
	}
	resync := slices.ContainsFunc(ev.Changes, func(change WorktreeChange) bool { return change.Kind == WorktreeChangeResync })
	switch sources[0] {
	case SourceWatcher:
		if resync {
			return ProducerWatcherResync
		}
		return ProducerWatcherEvent
	case SourceMutation:
		if resync {
			return ProducerMutationResync
		}
		return ProducerMutationEvent
	case SourceGitHost:
		return ProducerGitHostEvent
	case SourceTTL:
	}
	return ProducerUnknown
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
	}
	changes := normalizeWorktreeChanges(rootKey(ev.ProjectDir), ev.Paths, ev.Changes, ev.Source)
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

// RegisterObserver subscribes to the shared stream, which invalidates source
// caches.
func RegisterObserver(obs Observer) func() { return sharedBus.register(obs) }

// Notify publishes ev on the shared stream.
func Notify(ctx context.Context, ev Event) { sharedBus.notify(ctx, ev) }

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
		physDir, physPath := rootKey(dir), rootKey(path)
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

// PhysicalKey resolves dir to its canonical physical directory key outside
// caller locks so lock-held epoch/debouncer comparisons avoid filesystem I/O.
func PhysicalKey(dir string) string {
	return rootKey(dir)
}

// CurrentEpoch returns the current generation, initializing a clean root at one.
func CurrentEpoch(root string) Epoch {
	return CurrentEpochByKey(rootKey(root))
}

// CurrentEpochByKey returns the current generation for a pre-resolved physical
// key without performing filesystem canonicalization.
func CurrentEpochByKey(key string) Epoch { return sharedBus.epochs.current(key) }

// EpochCurrent reports whether root still has the supplied generation.
func EpochCurrent(root string, epoch Epoch) bool { return CurrentEpoch(root) == epoch }

// EpochCurrentByKey reports whether a pre-resolved physical key still has the
// supplied generation without performing filesystem canonicalization.
func EpochCurrentByKey(key string, epoch Epoch) bool {
	return key != "" && CurrentEpochByKey(key) == epoch
}
