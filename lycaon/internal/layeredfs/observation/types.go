// Package observation implements live trunk visibility coordination, cache
// invalidation dispatch, structured source observation provenance tracking,
// watcher overflow uncertainty handling, trunk.changed notices, and
// verification receipt staleness evaluation.
package observation

import (
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

var (
	ErrInvalidVisibilityFacts = errors.New("observation: invalid adapter visibility facts")
)

// UntouchedVisibilityMode declares whether untouched paths resolve against live trunk,
// a fixed materialized seed, or an unbound/unknown view.
type UntouchedVisibilityMode string

const (
	VisibilityLive    UntouchedVisibilityMode = "live"
	VisibilityFixed   UntouchedVisibilityMode = "fixed"
	VisibilityUnknown UntouchedVisibilityMode = "unknown"
)

// AttributionCompleteness declares whether server read observations capture all reads,
// a kernel-cached partial subset, a materialized snapshot, or an unbound/unknown view.
type AttributionCompleteness string

const (
	CompletenessComplete             AttributionCompleteness = "exact"
	CompletenessPartialKernelCached  AttributionCompleteness = "kernel_cached_partial"
	CompletenessMaterializedSnapshot AttributionCompleteness = "materialized_snapshot"
	CompletenessUnknown              AttributionCompleteness = "unknown"
)

// VisibilityFacts declares a view's source visibility, cache invalidation and read attribution as
// typed facts. Invalidation facts apply only to a live view.
type VisibilityFacts struct {
	AdapterName                        string                  `json:"adapter_name"`
	UntouchedVisibility                UntouchedVisibilityMode `json:"untouched_visibility"`
	SupportsInvalidation               bool                    `json:"supports_invalidation"`
	SupportsNegativeLookupInvalidation bool                    `json:"supports_negative_lookup_invalidation"`
	SupportsDirCookieInvalidation      bool                    `json:"supports_dir_cookie_invalidation"`
	InvalidationVerified               bool                    `json:"invalidation_verified"`
	AttributionCompleteness            AttributionCompleteness `json:"attribution_completeness"`
}

// Live reports whether untouched paths resolve against the live source.
func (f VisibilityFacts) Live() bool { return f.UntouchedVisibility == VisibilityLive }

// InvalidationKind identifies the target of an adapter cache invalidation event.
type InvalidationKind string

const (
	InvalidateEntry        InvalidationKind = "invalidate_entry"
	InvalidateAttr         InvalidationKind = "invalidate_attr"
	InvalidateNegativeName InvalidationKind = "invalidate_negative_name"
	InvalidateDirectory    InvalidationKind = "invalidate_directory"
	InvalidateAllUncertain InvalidationKind = "invalidate_all_uncertain"
)

// InvalidationEvent describes a targeted cache invalidation dispatched to a mounted adapter.
type InvalidationEvent struct {
	Kind             InvalidationKind        `json:"kind"`
	ViewID           string                  `json:"view_id"`
	Path             layeredfs.QualifiedPath `json:"path"`
	ParentDir        layeredfs.QualifiedPath `json:"parent_dir,omitempty"`
	ChildName        string                  `json:"child_name,omitempty"`
	SourceGeneration uint64                  `json:"source_generation"`
	Reason           string                  `json:"reason,omitempty"`
}

// InvalidationSink receives targeted cache invalidations from a Tracker.
type InvalidationSink interface {
	Invalidate(ev InvalidationEvent)
}

// InvalidationFunc adapts a function to an InvalidationSink.
type InvalidationFunc func(ev InvalidationEvent)

// Invalidate calls fn(ev).
func (fn InvalidationFunc) Invalidate(ev InvalidationEvent) {
	if fn != nil {
		fn(ev)
	}
}

// ObservationProvenance distinguishes how a source observation was established.
type ObservationProvenance string

const (
	ProvenanceServerFSRequest   ObservationProvenance = "server_fs_request"
	ProvenanceUncertainOverflow ObservationProvenance = "uncertain_overflow"
)

// WatchEpoch identifies a monotonic watcher epoch for a root.
type WatchEpoch struct {
	BootID string `json:"boot_id,omitempty"`
	Value  uint64 `json:"value,omitempty"`
}

// Valid reports whether e carries a complete boot and epoch identity.
func (e WatchEpoch) Valid() bool {
	return e.BootID != "" && e.Value != 0
}

// Before reports whether e precedes other or cannot be proven to be at or after other.
func (e WatchEpoch) Before(other WatchEpoch) bool {
	if !other.Valid() {
		return false
	}
	if !e.Valid() || e.BootID != other.BootID {
		return true
	}
	return e.Value < other.Value
}

// SourceObservation records a structured observation of a path in a worker view.
type SourceObservation struct {
	ObservationID    string                    `json:"observation_id"`
	Path             layeredfs.QualifiedPath   `json:"path"`
	Layer            layeredfs.LayerSource     `json:"layer"`
	Kind             layeredfs.ObservationKind `json:"kind"`
	Provenance       ObservationProvenance     `json:"provenance"`
	Completeness     AttributionCompleteness   `json:"completeness"`
	Uncertain        bool                      `json:"uncertain"`
	SHA256           string                    `json:"sha256,omitempty"`
	Size             int64                     `json:"size"`
	ModTimeNS        int64                     `json:"mod_time_ns"`
	Ino              uint64                    `json:"ino,omitempty"`
	SourceGeneration uint64                    `json:"source_generation"`
	WatchEpoch       WatchEpoch                `json:"watch_epoch,omitempty"`
}

// TrunkChangeKind classifies an external mutation on a live trunk root.
type TrunkChangeKind string

const (
	TrunkWriteInPlace  TrunkChangeKind = "write_in_place"
	TrunkAtomicReplace TrunkChangeKind = "atomic_replace"
	TrunkCreate        TrunkChangeKind = "create"
	TrunkDelete        TrunkChangeKind = "delete"
	TrunkRename        TrunkChangeKind = "rename"
)

// TrunkChangeEvent describes a change to a path in the live trunk.
type TrunkChangeEvent struct {
	Path             layeredfs.QualifiedPath  `json:"path"`
	PreviousPath     *layeredfs.QualifiedPath `json:"previous_path,omitempty"`
	Kind             TrunkChangeKind          `json:"kind"`
	NewSHA256        string                   `json:"new_sha256,omitempty"`
	NewSize          int64                    `json:"new_size"`
	NewModTimeNS     int64                    `json:"new_mod_time_ns"`
	NewIno           uint64                   `json:"new_ino,omitempty"`
	NewDev           uint64                   `json:"new_dev,omitempty"`
	SourceGeneration uint64                   `json:"source_generation,omitempty"`
	OccurredAt       time.Time                `json:"occurred_at"`
}

// TrunkChangedNotice is the structured model notification emitted at the next model request.
// It informs the worker of changed observed paths without granting authority or selecting merge bases.
type TrunkChangedNotice struct {
	EventType            string                    `json:"event_type"`
	ViewID               string                    `json:"view_id"`
	AffectedPaths        []layeredfs.QualifiedPath `json:"affected_paths"`
	ObservationRefs      []string                  `json:"observation_refs"`
	UncertainOverflow    bool                      `json:"uncertain_overflow"`
	OverflowReasons      []string                  `json:"overflow_reasons,omitempty"`
	SourceGeneration     uint64                    `json:"source_generation"`
	GrantsAuthority      bool                      `json:"grants_authority"`
	EstablishesMergeBase bool                      `json:"establishes_merge_base"`
}

const (
	TrunkChangedEventType = "trunk.changed"

	StaleReasonObservedDependencyChanged          = "observed_dependency_changed"
	StaleReasonIncompleteAttributionScopeAdvanced = "incomplete_attribution_scope_generation_advanced"
	StaleReasonWatcherOverflowUncertain           = "watcher_overflow_uncertain"
	StaleReasonCheckpointMismatch                 = "checkpoint_mismatch"
)

// ScopeGenerationSnapshot captures source generations and watch epochs at the start of a check.
type ScopeGenerationSnapshot struct {
	ScopeSourceGeneration uint64                `json:"scope_source_generation"`
	RootSourceGenerations map[string]uint64     `json:"root_source_generations,omitempty"`
	RootWatchEpochs       map[string]WatchEpoch `json:"root_watch_epochs,omitempty"`
}

// VerificationBinding binds a verification receipt to checkpoint, observed sources,
// attribution completeness, and enclosing scope source generation.
type VerificationBinding struct {
	ReceiptID                   string                    `json:"receipt_id"`
	ViewID                      string                    `json:"view_id"`
	CheckpointID                string                    `json:"checkpoint_id,omitempty"`
	ObservedSources             []SourceObservation       `json:"observed_sources"`
	ReadAttributionCompleteness AttributionCompleteness   `json:"read_attribution_completeness"`
	EnclosingScopeRoots         []string                  `json:"enclosing_scope_roots"`
	ScopeSourceGeneration       uint64                    `json:"scope_source_generation"`
	RootSourceGenerations       map[string]uint64         `json:"root_source_generations,omitempty"`
	RootWatchEpochs             map[string]WatchEpoch     `json:"root_watch_epochs,omitempty"`
	ChangedSinceStart           []layeredfs.QualifiedPath `json:"changed_since_start,omitempty"`
	BoundAt                     time.Time                 `json:"bound_at"`
}

// ReceiptFreshnessResult reports whether a bound verification receipt remains fresh or is stale.
type ReceiptFreshnessResult struct {
	ReceiptID           string                    `json:"receipt_id"`
	CheckpointID        string                    `json:"checkpoint_id,omitempty"`
	Stale               bool                      `json:"stale"`
	StaleReason         string                    `json:"stale_reason,omitempty"`
	InvalidatingPaths   []layeredfs.QualifiedPath `json:"invalidating_paths,omitempty"`
	ObservationRefs     []string                  `json:"observation_refs,omitempty"`
	UncertainOverflow   bool                      `json:"uncertain_overflow"`
	EvaluatedGeneration uint64                    `json:"evaluated_generation"`
}
