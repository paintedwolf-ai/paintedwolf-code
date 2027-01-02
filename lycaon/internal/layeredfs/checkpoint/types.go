// Package checkpoint implements durable, immutable worker checkpoints,
// the 6-step publication transaction under the checkpoint barrier, exact-base
// validation, and transactional three-way promotion.
package checkpoint

import (
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// FormatVersion is the durable checkpoint manifest schema version.
const FormatVersion = 1

// Error identifies a sentinel error owned by the checkpoint package so callers
// can detect checkpoint failures by type without matching error prose.
type Error string

func (e Error) Error() string { return string(e) }

const (
	ErrCheckpointNotFound            Error = "checkpoint: checkpoint not found"
	ErrInvalidManifest               Error = "checkpoint: invalid or unsupported manifest"
	ErrMissingBaseBlob               Error = "checkpoint: missing exact base blob"
	ErrCorruptBlob                   Error = "checkpoint: blob digest or size mismatch"
	ErrOverlayFileLimitExceeded      Error = "checkpoint: overlay file count limit exceeded"
	ErrOverlayByteLimitExceeded      Error = "checkpoint: overlay byte limit exceeded"
	ErrContentChanged                Error = "checkpoint: view no longer holds the checkpoint's content"
	ErrRetentionFailed               Error = "checkpoint: retention reference commit failed"
	ErrOwnershipMismatch             Error = "checkpoint: checkpoint worker/task/project ownership mismatch"
	ErrGenerationMismatch            Error = "checkpoint: source generation mismatch"
	ErrStalePreviewTargetChanged     Error = "checkpoint: integration target changed since preview"
	ErrStalePreviewCheckpointChanged Error = "checkpoint: worker published a newer checkpoint since preview"
	ErrUnresolvedConflict            Error = "checkpoint: unresolved promotion conflict"
	ErrCheckpointRefConflict         Error = "checkpoint: destination git ref conflict"
	ErrUnauthorizedGitDir            Error = "checkpoint: gitdir or commondir outside authorized roots"
)

// TriggerKind identifies the boundary that requested checkpoint publication.
type TriggerKind string

const (
	TriggerWorkerCompletion TriggerKind = "worker_completion"
	TriggerExplicitCapture  TriggerKind = "explicit_capture"
)

// TriggerEvent records an individual checkpoint request coalesced into a publication.
type TriggerEvent struct {
	Kind        TriggerKind `json:"kind"`
	CommandID   string      `json:"command_id,omitempty"`
	BatchID     string      `json:"batch_id,omitempty"`
	RequestedAt time.Time   `json:"requested_at"`
}

// SourceObservation records a digest/version observation on a live source path
// without claiming untouched trunk paths are frozen in the checkpoint.
type SourceObservation struct {
	Path       layeredfs.QualifiedPath `json:"path"`
	Layer      layeredfs.LayerSource   `json:"layer"`
	Kind       layeredfs.EntryKind     `json:"kind"`
	Size       int64                   `json:"size,omitempty"`
	ModTime    time.Time               `json:"mod_time,omitempty"`
	SHA256     string                  `json:"sha256,omitempty"`
	ObservedAt time.Time               `json:"observed_at"`
}

// GitStashEntry records one worker stash entry, newest first.
type GitStashEntry struct {
	OID     string `json:"oid"`
	Message string `json:"message,omitempty"`
}

// GitIndexEntry records one staged entry in a worker's Git index.
type GitIndexEntry struct {
	Mode  string `json:"mode"`
	OID   string `json:"oid"`
	Stage int    `json:"stage,omitempty"`
	Path  string `json:"path"`
}

// PrivateGitSnapshot records private Git refs, stashes, staged index, and retained objects.
type PrivateGitSnapshot struct {
	HeadRef             string            `json:"head_ref,omitempty"`
	Refs                map[string]string `json:"refs,omitempty"`
	Stashes             []GitStashEntry   `json:"stashes,omitempty"`
	StagedIndex         []GitIndexEntry   `json:"staged_index,omitempty"`
	StagedIndexSet      bool              `json:"staged_index_set,omitempty"`
	IndexDigest         string            `json:"index_digest,omitempty"`
	RetainedObjects     []string          `json:"retained_objects,omitempty"`
	RetainedObjectBytes int64             `json:"retained_object_bytes,omitempty"`
	// Roots holds the refs of every private repository but the primary root's own, by RepositoryKey.
	Roots map[string]RootGitRefs `json:"roots,omitempty"`
	// ObjectCheckpoints names further checkpoints whose exported objects these refs reach.
	ObjectCheckpoints []string `json:"object_checkpoints,omitempty"`
	// Unsaved names repositories of the worker's own whose commits this checkpoint does not hold.
	Unsaved []UnsavedRepository `json:"unsaved,omitempty"`
	// PriorLandedRefs maps ref names to the OID already landed by an earlier
	// checkpoint of the same worker, allowing a later round to advance the
	// worker ref via compare-and-swap.
	PriorLandedRefs map[string]string `json:"-"`
}

// UnsavedRepository is a repository of the worker's own whose commits the checkpoint does not hold, or a
// folder with several. Reason is a privategit.UnsavedReason.
type UnsavedRepository struct {
	Path   layeredfs.QualifiedPath `json:"path"`
	Reason string                  `json:"reason"`
}

// RootGitRefs records the private refs, stashes, and staged index of one repository.
type RootGitRefs struct {
	// Made is a repository the worker made. The project has none there, so its commits never land in one.
	Made            bool              `json:"made,omitempty"`
	HeadRef         string            `json:"head_ref,omitempty"`
	Refs            map[string]string `json:"refs,omitempty"`
	Stashes         []GitStashEntry   `json:"stashes,omitempty"`
	StagedIndex     []GitIndexEntry   `json:"staged_index,omitempty"`
	StagedIndexSet  bool              `json:"staged_index_set,omitempty"`
	IndexDigest     string            `json:"index_digest,omitempty"`
	PriorLandedRefs map[string]string `json:"-"`
}

// HasRefs reports whether any root of this snapshot has refs to import.
func (g PrivateGitSnapshot) HasRefs() bool {
	if len(g.Refs) > 0 {
		return true
	}
	for _, root := range g.Roots {
		if len(root.Refs) > 0 {
			return true
		}
	}
	return false
}

// AffectedRootIDs returns every root ID that receives file changes or Git ref
// imports from this manifest, sorted and deduplicated.
func (m Manifest) AffectedRootIDs(primaryRoot string) []string {
	seen := map[string]struct{}{}
	for _, e := range m.Entries {
		if id := strings.TrimSpace(e.Path.RootID); id != "" {
			seen[id] = struct{}{}
		}
	}
	if len(m.PrivateGit.Refs) > 0 {
		if id := strings.TrimSpace(primaryRoot); id != "" {
			seen[id] = struct{}{}
		}
	}
	for key, rgit := range m.PrivateGit.Roots {
		if len(rgit.Refs) > 0 {
			rootID, _, _ := strings.Cut(key, "/")
			if id := strings.TrimSpace(rootID); id != "" {
				seen[id] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// ResourceAccounting tracks explicit overlay file, content, metadata, and retained object budgets.
type ResourceAccounting struct {
	ChangedFiles        int   `json:"changed_files"`
	ChangedBytes        int64 `json:"changed_bytes"`
	BaseBytes           int64 `json:"base_bytes"`
	MetadataBytes       int64 `json:"metadata_bytes"`
	RetainedObjectBytes int64 `json:"retained_object_bytes"`
	TotalOverlayBytes   int64 `json:"total_overlay_bytes"`
}

// ManifestEntry captures a single changed path, its immutable final state, and its exact base.
type ManifestEntry struct {
	Path              layeredfs.QualifiedPath   `json:"path"`
	Kind              layeredfs.EntryKind       `json:"kind"`
	Deleted           bool                      `json:"deleted,omitempty"`
	DirectoryReplaced bool                      `json:"directory_replaced,omitempty"`
	ContentChanged    bool                      `json:"content_changed,omitempty"`
	MetadataChanged   bool                      `json:"metadata_changed,omitempty"`
	Final             layeredfs.ChangeFinalAttr `json:"final,omitempty"`
	Base              layeredfs.BaseCapture     `json:"base"`
	CandidateBases    []layeredfs.BaseCapture   `json:"candidate_bases,omitempty"`
}

// Manifest is the versioned, immutable representation of a published worker checkpoint.
type Manifest struct {
	CheckpointID       string               `json:"checkpoint_id"`
	FormatVersion      int                  `json:"format_version"`
	WorkerID           string               `json:"worker_id"`
	TaskID             string               `json:"task_id"`
	ProjectID          string               `json:"project_id"`
	SourceGeneration   string               `json:"source_generation"`
	SelectedRoots      []layeredfs.RootSpec `json:"selected_roots"`
	ParentCheckpoints  []string             `json:"parent_checkpoints,omitempty"`
	Trigger            TriggerKind          `json:"trigger"`
	CoalescedTriggers  []TriggerEvent       `json:"coalesced_triggers,omitempty"`
	Entries            []ManifestEntry      `json:"entries"`
	SourceObservations []SourceObservation  `json:"source_observations,omitempty"`
	PrivateGit         PrivateGitSnapshot   `json:"private_git,omitempty"`
	ResourceAccounting ResourceAccounting   `json:"resource_accounting"`
	CreatedAt          time.Time            `json:"created_at"`
}

// CheckpointParentLayer mounts an immutable published checkpoint as a read-only
// layeredfs.ParentLayer for stacked worker views.
type CheckpointParentLayer struct {
	*layeredfs.MemoryParentLayer
}

var _ layeredfs.ParentLayer = (*CheckpointParentLayer)(nil)

// NewCheckpointParentLayer constructs a read-only ParentLayer backed by immutable store blobs.
func NewCheckpointParentLayer(store *Store, manifest Manifest) (*CheckpointParentLayer, error) {
	if store == nil {
		return nil, fmt.Errorf("checkpoint: store is required")
	}
	mem := layeredfs.NewMemoryParentLayer()
	for _, entry := range manifest.Entries {
		pe, err := manifestEntryToParentEntry(store, entry)
		if err != nil {
			return nil, err
		}
		mem.SetEntry(entry.Path, pe)
	}
	for _, entry := range manifest.Entries {
		if !entry.Deleted && entry.Kind != layeredfs.EntryAbsent {
			ensureParentDirs(mem, entry.Path, manifest.CreatedAt)
		}
	}
	return &CheckpointParentLayer{
		MemoryParentLayer: mem,
	}, nil
}

// ensureParentDirs adds the folders above qpath the manifest does not record. Sealed overlays record
// only files and links, and older ones record a file that became a folder as deleted.
func ensureParentDirs(mem *layeredfs.MemoryParentLayer, qpath layeredfs.QualifiedPath, modTime time.Time) {
	dir := path.Dir(qpath.Rel)
	for dir != "." && dir != "/" && dir != "" {
		anc := layeredfs.QualifiedPath{RootID: qpath.RootID, Rel: dir}
		if held, ok, _ := mem.Lookup(anc); !ok || held.Kind == layeredfs.EntryAbsent {
			mem.SetEntry(anc, layeredfs.ParentEntry{
				Kind:      layeredfs.EntryDirectory,
				Mode:      fs.ModeDir | 0o755,
				ModTime:   modTime,
				Synthetic: !ok,
				Replaced:  ok,
			})
		}
		dir = path.Dir(dir)
	}
}

func manifestEntryToParentEntry(store *Store, entry ManifestEntry) (layeredfs.ParentEntry, error) {
	if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
		return layeredfs.ParentEntry{Kind: layeredfs.EntryAbsent}, nil
	}
	pe := layeredfs.ParentEntry{
		Kind:       entry.Kind,
		Mode:       entry.Final.Mode,
		Size:       entry.Final.Size,
		ModTime:    entry.Final.ModTime,
		SHA256:     entry.Final.SHA256,
		LinkTarget: entry.Final.LinkTarget,
		Xattrs:     cloneXattrs(entry.Final.Xattrs),
		LinkGroup:  entry.Final.HardLinkGroup,
		Replaced:   entry.Kind == layeredfs.EntryDirectory && (entry.Base.Kind == layeredfs.EntryRegular || entry.Base.Kind == layeredfs.EntrySymlink),
	}
	if entry.Kind == layeredfs.EntryRegular {
		blobPath, err := store.VerifyBlob(entry.Final.SHA256, entry.Final.Size)
		if err != nil {
			return layeredfs.ParentEntry{}, err
		}
		pe.BackingAbs = blobPath
	}
	return pe, nil
}

func cloneXattrs(in map[string][]byte) map[string][]byte {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(in))
	for k, v := range in {
		out[k] = append([]byte(nil), v...)
	}
	return out
}
