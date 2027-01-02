// Package privategit implements lazy private worker Git initialization,
// the engine-retained content-addressed object store, write-leg repository
// operations, and checkpointed idempotent namespaced ref import.
package privategit

import (
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

var (
	// ErrUnauthorizedGitTarget is returned when a gitlink, commondir, or alternate
	// points outside the authorized workspace/repository roots.
	ErrUnauthorizedGitTarget = fmt.Errorf("%w: unauthorized git metadata target", layeredfs.ErrPathEscape)
	// errNotFollowed is Git metadata behind a link.
	errNotFollowed = fmt.Errorf("%w: links are not followed", ErrUnauthorizedGitTarget)

	// ErrNativeToolGitMutationForbidden is returned when a native file-editing tool
	// attempts to directly mutate .git metadata paths.
	ErrNativeToolGitMutationForbidden = fmt.Errorf("%w: direct native file-tool mutation of .git is forbidden", fs.ErrPermission)

	// ErrIdentityMismatch is a worker that does not own the private worktree it names.
	ErrIdentityMismatch = errors.New("privategit: worker or checkpoint identity mismatch")

	// ErrSeedLimitExceeded is returned when materialized seeding exceeds
	// configured file count or byte limits.
	ErrSeedLimitExceeded = errors.New("privategit: materialized seed limit exceeded")

	// ErrCorruptObjectStore is returned when imported Git objects fail integrity or
	// connectivity verification.
	ErrCorruptObjectStore = errors.New("privategit: object integrity or connectivity check failed")

	// ErrMountedWorktreeUnavailable is returned when a mounted view has no bound
	// host-owned FUSE/NFS mounted workspace path or when the mounted path is not active.
	ErrMountedWorktreeUnavailable = errors.New("privategit: mounted workspace worktree path is unavailable or not mounted")

	// ErrNoSourceRepository is returned when a path genuinely has never had a source
	// Git repository (nor an established or failed private repository in the view).
	ErrNoSourceRepository = errors.New("privategit: no source git repository at path")

	// ErrInvalidRepoStateRecord is returned when a persisted per-view repository state
	// record cannot be read, parsed, or validated.
	ErrInvalidRepoStateRecord = errors.New("privategit: invalid or unreadable repository state record")

	// ErrLeaseNotFound is returned when a lease ID is unknown or already released.
	ErrLeaseNotFound = errors.New("privategit: lease not found")
)

// LeaseKind classifies an active object retention lease in the engine-retained store.
type LeaseKind string

const (
	LeaseView         LeaseKind = "view"
	LeaseCheckpoint   LeaseKind = "checkpoint"
	LeaseStackedChild LeaseKind = "stacked_child"
)

// StoreMetrics reports cumulative object and byte accounting for the retained store.
// RetainedObjects is the number of unique logical Git object OIDs retained in the store
// (deduplicated across loose shards and packfiles). RetainedBytes is the total on-disk
// byte count stored in objects/ across loose object files and pack/index files (.pack + .idx).
// StartupInitDuration records the wall-clock duration spent reconstructing stock on store open/reopen.
type StoreMetrics struct {
	ObjectsImported     int64         `json:"objects_imported"`
	ObjectsReused       int64         `json:"objects_reused"`
	BytesImported       int64         `json:"bytes_imported"`
	BytesReused         int64         `json:"bytes_reused"`
	BytesNewlyWritten   int64         `json:"bytes_newly_written"`
	RetainedObjects     int64         `json:"retained_objects"`
	RetainedBytes       int64         `json:"retained_bytes"`
	StartupInitDuration time.Duration `json:"startup_init_duration"`
}

// StockInventory reports an explicit, cancellable qualification inventory of the retained
// object store on disk outside the routine O(1) Metrics() hot path.
type StockInventory struct {
	LogicalObjects int64 `json:"logical_objects"`
	LooseObjects   int64 `json:"loose_objects"`
	PackedObjects  int64 `json:"packed_objects"`
	StoredBytes    int64 `json:"stored_bytes"`
	LooseBytes     int64 `json:"loose_bytes"`
	PackBytes      int64 `json:"pack_bytes"`
	Complete       bool  `json:"complete"`
}

// InitState represents the lifecycle state of a private repository in a view.
type InitState string

const (
	StateUninitialized InitState = "uninitialized"
	StatePending       InitState = "pending"
	StateReady         InitState = "ready"
	StateFailed        InitState = "failed"
)

// InitMetrics records first-use or seed-time repository initialization cost.
type InitMetrics struct {
	State           InitState     `json:"state"`
	ObjectsImported int64         `json:"objects_imported"`
	ObjectsReused   int64         `json:"objects_reused"`
	BytesImported   int64         `json:"bytes_imported"`
	BytesReused     int64         `json:"bytes_reused"`
	Duration        time.Duration `json:"duration"`
	Attempts        int           `json:"attempts"`
}

// AccessOrigin distinguishes OS/shell filesystem operations from native file tools.
type AccessOrigin string

const (
	OriginFilesystem AccessOrigin = "filesystem"
	OriginNativeTool AccessOrigin = "native_tool"
)

// MountedViewBinding records the adapter/supervisor-owned mount identity and lifecycle
// facts that bind a worker view, root, and layeredfs.Core to a mounted workspace path.
type MountedViewBinding struct {
	ViewID string
	// CoreViewID names the view whose Core serves a non-primary root; empty means ViewID.
	CoreViewID string
	WorkerID   string
	RootID     string
	TrunkDir   string
	MountPath  string
	// BranchDir is the worker's folder, where its tools ask for the view; empty on a non-primary root.
	BranchDir string
	// Mounted is the binding adapter's declared preparation: true only for an adapter that mounts
	// the workspace, never for one that copies it.
	Mounted      bool
	Core         *layeredfs.Core
	MountID      string
	ConnectionID string
	Active       bool
	IsActive     func() bool
}

// SeedLimits bounds materialized fallback workspace seeding.
type SeedLimits struct {
	MaxEntries int64
	MaxBytes   int64
}

// MaterializedSeedConfig configures materialized fallback seeding and private Git preparation.
type MaterializedSeedConfig struct {
	ViewID            string
	WorkerID          string
	TrunkDir          string
	TargetDir         string
	Core              *layeredfs.Core
	AuthorizedGitDirs []string
	Limits            SeedLimits
}

// MaterializedSeedResult reports the outcome of materialized fallback seeding.
type MaterializedSeedResult struct {
	EntriesSeeded int64
	BytesSeeded   int64
	Repositories  []string
	RepoMetrics   map[string]InitMetrics
}

// SeededRepo names private metadata a materialized seed built for one repository in its worktree.
type SeededRepo struct {
	RepoRel       string
	PrivateGitDir string
	Metrics       InitMetrics
}

// MaterializedRepoAt is a seeded repository in place, with what it started from.
type MaterializedRepoAt struct {
	RepoRel     string            `json:"repo_rel"`
	InitialHead string            `json:"initial_head,omitempty"`
	InitialRefs map[string]string `json:"initial_refs,omitzero"`
	Metrics     InitMetrics       `json:"metrics"`
}

// MaterializedViewBinding hands a seeded materialized worktree to this manager.
type MaterializedViewBinding struct {
	// CoreViewID names the view whose Core this one shares, for a secondary root of one worker.
	CoreViewID string
	// BranchDir is the worker's folder, where its tools ask for the view; empty on a non-primary root.
	BranchDir string
	// Installed are repositories already in the worktree, from an earlier process's adoption.
	Installed   []MaterializedRepoAt
	ViewID      string
	WorkerID    string
	RootID      string
	TrunkDir    string
	WorktreeDir string
	Core        *layeredfs.Core
	Repos       []SeededRepo
}

// StashEntry captures one recoverable worker stash entry at checkpoint time.
type StashEntry struct {
	Ref     string `json:"ref"`
	OID     string `json:"oid"`
	Message string `json:"message"`
}

// IndexEntry captures one staged entry in a repository's Git index.
type IndexEntry struct {
	Mode  string `json:"mode"`
	OID   string `json:"oid"`
	Stage int    `json:"stage,omitempty"`
	Path  string `json:"path"`
}

// CheckpointGitState holds the immutable checkpointed Git state of one of a worker view's repositories.
type CheckpointGitState struct {
	ViewID         string                 `json:"view_id"`
	RepoRel        string                 `json:"repo_rel"`
	WorkerID       string                 `json:"worker_id"`
	CheckpointID   string                 `json:"checkpoint_id"`
	HeadSymbolic   string                 `json:"head_symbolic"`
	HeadOID        string                 `json:"head_oid"`
	DetachedHead   bool                   `json:"detached_head"`
	Refs           map[string]string      `json:"refs"`
	InitialRefs    map[string]string      `json:"initial_refs"`
	DeletedRefs    []string               `json:"deleted_refs"`
	Tags           map[string]string      `json:"tags"`
	Stashes        []StashEntry           `json:"stashes"`
	IndexDigest    string                 `json:"index_digest"`
	StagedIndex    []IndexEntry           `json:"staged_index,omitempty"`
	StagedIndexSet bool                   `json:"staged_index_set,omitempty"`
	Artifact       CheckpointGitArtifacts `json:"artifact"`
}

// CheckpointGitArtifacts holds the object lease of a checkpoint.
type CheckpointGitArtifacts struct {
	LeaseID       string   `json:"lease_id"`
	ReachableOIDs []string `json:"reachable_oids"`
}
