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
	// HeadMoved means this checkout stands on another commit or branch, or may:
	// its position could not be read. Other refs may have changed with it.
	HeadMoved Kind = iota + 1
	// WorktreeChanged means files changed in the working tree.
	WorktreeChanged
	// IndexChanged invalidates status without asserting a source or HEAD change.
	IndexChanged
	// RefsChanged means a tag, a remote branch or a branch of another checkout
	// changed, as after a fetch, a push or a commit there. This checkout did not
	// move.
	RefsChanged

	kindEnd
)

// Valid reports whether k is one of the kinds above.
func (k Kind) Valid() bool { return k > 0 && k < kindEnd }

// LeavesTree reports a change inside the repository that no file in the working
// tree and no reader of HEAD can see.
func (k Kind) LeavesTree() bool { return k == IndexChanged || k == RefsChanged }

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
	// Paths are the changed paths for WorktreeChanged; empty for the other kinds.
	Paths []string
	// Changes classifies WorktreeChanged paths from structured producer facts.
	Changes []WorktreeChange
	// Source is who reported an event that names no changes. A producer may
	// state it here for all its changes; delivery then moves it onto each
	// change, because one delivered event can join several producers.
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
	if opening, ok := ev.PureOpening(); ok {
		through = opening.Epoch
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

// RegisterObserver subscribes to the shared stream, which invalidates source
// caches.
func RegisterObserver(obs Observer) func() { return sharedBus.register(obs) }

// RegisterDelivered subscribes to the end of deliveries on the shared stream.
// observe runs once every observer has the change, and must not block.
func RegisterDelivered(observe func(root string)) func() { return sharedBus.delivered.add(observe) }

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

// CurrentEpoch returns the current generation, initializing a clean root at one.
func CurrentEpoch(root string) Epoch {
	return CurrentEpochByKey(physicalDir(root))
}

// CurrentEpochByKey returns the current generation for a pre-resolved physical
// key without performing filesystem canonicalization.
func CurrentEpochByKey(key string) Epoch { return sharedBus.epochs.current(key) }

// EpochCurrent reports whether root still has the supplied generation.
func EpochCurrent(root string, epoch Epoch) bool { return CurrentEpoch(root) == epoch }
