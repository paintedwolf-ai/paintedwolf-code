package checkpoint

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// TargetObservation captures the live integration target state for a path at Preview time.
type TargetObservation struct {
	Path            layeredfs.QualifiedPath `json:"path"`
	Kind            layeredfs.EntryKind     `json:"kind"`
	Mode            fs.FileMode             `json:"mode,omitempty"`
	Size            int64                   `json:"size,omitempty"`
	ModTime         time.Time               `json:"mod_time,omitempty"`
	SHA256          string                  `json:"sha256,omitempty"`
	LinkTarget      string                  `json:"link_target,omitempty"`
	DirectorySHA256 string                  `json:"directory_sha256,omitempty"`
	DirEmpty        bool                    `json:"dir_empty,omitempty"`

	// target is the place Path named when it was observed.
	target layeredfs.QualifiedPath
}

// PlannedActionKind identifies the promotion operation to execute on the target tree.
type PlannedActionKind string

const (
	ActionNoop                  PlannedActionKind = "noop"
	ActionWriteRegular          PlannedActionKind = "write_regular"
	ActionDelete                PlannedActionKind = "delete"
	ActionMkdir                 PlannedActionKind = "mkdir"
	ActionReplaceWithDirectory  PlannedActionKind = "replace_with_directory"
	ActionReplaceDirWithRegular PlannedActionKind = "replace_dir_with_regular"
	ActionSymlink               PlannedActionKind = "symlink"
	ActionHardLink              PlannedActionKind = "hard_link"
)

// PlannedChange describes one validated mutation in a PromotionPreview.
type PlannedChange struct {
	Path              layeredfs.QualifiedPath  `json:"path"`
	Action            PlannedActionKind        `json:"action"`
	Mode              fs.FileMode              `json:"mode,omitempty"`
	MergedBytes       []byte                   `json:"merged_bytes,omitempty"`
	MergedSHA256      string                   `json:"merged_sha256,omitempty"`
	LinkTarget        string                   `json:"link_target,omitempty"`
	HardLinkGroup     string                   `json:"hard_link_group,omitempty"`
	HardLinkSource    *layeredfs.QualifiedPath `json:"hard_link_source,omitempty"`
	Xattrs            map[string][]byte        `json:"xattrs,omitempty"`
	DirectoryReplaced bool                     `json:"directory_replaced,omitempty"`
}

// PromotionPreview binds planned changes, conflicts, and verification obligations
// to a specific immutable CheckpointID and observed target state.
type PromotionPreview struct {
	renamed             map[layeredfs.QualifiedPath]layeredfs.QualifiedPath
	fresh               map[layeredfs.QualifiedPath]bool
	PreviewID           string                       `json:"preview_id"`
	CheckpointID        string                       `json:"checkpoint_id"`
	WorkerID            string                       `json:"worker_id"`
	TaskID              string                       `json:"task_id"`
	ProjectID           string                       `json:"project_id"`
	SourceGeneration    string                       `json:"source_generation"`
	TargetObservations  map[string]TargetObservation `json:"target_observations"`
	StaleSourceWarnings []string                     `json:"stale_source_warnings,omitempty"`
	PlannedChanges      []PlannedChange              `json:"planned_changes"`
	Conflicts           []PromotionConflict          `json:"conflicts,omitempty"`
	// Kept are changes that nobody chose to leave out and that stay out because of what was kept: a
	// folder with a kept path in it stays, and so does what is in a kept folder.
	Kept                 []layeredfs.QualifiedPath `json:"kept,omitempty"`
	RequiresVerification bool                      `json:"requires_verification"`
	CreatedAt            time.Time                 `json:"created_at"`
}

// ProjectEntry identifies the place already inspected for a checkpoint
// path. A new child beneath a replaced link has no project entry.
func (preview *PromotionPreview) ProjectEntry(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, bool) {
	if current, renamed := preview.renamed[path]; renamed {
		path = current
	}
	if preview.fresh[path] {
		return path, false
	}
	if obs, ok := preview.TargetObservations[pathKey(path)]; ok && obs.target.RootID != "" {
		return obs.target, true
	}
	return path, true
}

// PreviewRequest specifies ownership assertions and optional manual conflict resolutions.
type PreviewRequest struct {
	CheckpointID             string
	ExpectedWorkerID         string
	ExpectedTaskID           string
	ExpectedProjectID        string
	ExpectedSourceGeneration string
	Resolutions              map[layeredfs.QualifiedPath]ConflictResolution
}

// PromoterConfig configures a transactional Promoter.
type PromoterConfig struct {
	Store       *Store
	TargetRoots map[string]string
	// PrimaryRoot is the target root that receives the manifest's top-level Git refs.
	PrimaryRoot string
	// RetainedGitObjects are the engine's retained object stores the checkpoint's Git history builds on.
	RetainedGitObjects []string
}

// Promoter executes exact-base three-way preview and transactional promotion.
type Promoter struct {
	cfg     PromoterConfig
	seq     atomic.Uint64
	applyMu sync.Mutex
	targets *promotionTargets
}

// NewPromoter creates a Promoter bound to a Store and target roots.
func NewPromoter(cfg PromoterConfig) (*Promoter, error) {
	if cfg.Store == nil || len(cfg.TargetRoots) == 0 {
		return nil, fmt.Errorf("checkpoint: Store and TargetRoots are required")
	}
	if strings.TrimSpace(cfg.TargetRoots[cfg.PrimaryRoot]) == "" {
		return nil, fmt.Errorf("checkpoint: PrimaryRoot %q names no target root", cfg.PrimaryRoot)
	}
	cfg.TargetRoots = maps.Clone(cfg.TargetRoots)
	return &Promoter{cfg: cfg, targets: &promotionTargets{store: cfg.Store, roots: cfg.TargetRoots, ops: &SourceOps{}}}, nil
}

// Preview computes a deterministic three-way promotion preview solely from the immutable checkpoint.
func (pr *Promoter) Preview(_ context.Context, req PreviewRequest) (*PromotionPreview, error) {
	pr.targets.holdRoots()
	defer pr.targets.releaseRoots()
	m, err := pr.cfg.Store.LoadManifest(req.CheckpointID)
	if err != nil {
		return nil, err
	}
	if err := validatePreviewOwnership(m, req); err != nil {
		return nil, err
	}
	landing, err := pr.previewLanding(m, req.Resolutions)
	if err != nil {
		return nil, err
	}
	return &PromotionPreview{
		PreviewID:            fmt.Sprintf("prev-%s-%d", m.CheckpointID, pr.seq.Add(1)),
		CheckpointID:         m.CheckpointID,
		WorkerID:             m.WorkerID,
		TaskID:               m.TaskID,
		ProjectID:            m.ProjectID,
		SourceGeneration:     m.SourceGeneration,
		TargetObservations:   landing.observed,
		renamed:              landing.renamed,
		fresh:                landing.fresh,
		StaleSourceWarnings:  landing.warnings,
		PlannedChanges:       landing.planned,
		Conflicts:            landing.conflicts,
		Kept:                 landing.kept.unchosen,
		RequiresVerification: landing.verify || len(landing.conflicts) > 0,
		CreatedAt:            time.Now().UTC(),
	}, nil
}

func validatePreviewOwnership(m Manifest, req PreviewRequest) error {
	if req.ExpectedWorkerID != "" && m.WorkerID != req.ExpectedWorkerID {
		return fmt.Errorf("%w: worker got %q want %q", ErrOwnershipMismatch, m.WorkerID, req.ExpectedWorkerID)
	}
	if req.ExpectedTaskID != "" && m.TaskID != req.ExpectedTaskID {
		return fmt.Errorf("%w: task got %q want %q", ErrOwnershipMismatch, m.TaskID, req.ExpectedTaskID)
	}
	if req.ExpectedProjectID != "" && m.ProjectID != req.ExpectedProjectID {
		return fmt.Errorf("%w: project got %q want %q", ErrOwnershipMismatch, m.ProjectID, req.ExpectedProjectID)
	}
	if req.ExpectedSourceGeneration != "" && m.SourceGeneration != req.ExpectedSourceGeneration {
		return fmt.Errorf("%w: generation got %q want %q", ErrGenerationMismatch, m.SourceGeneration, req.ExpectedSourceGeneration)
	}
	return nil
}

func pickMode(a, b fs.FileMode) fs.FileMode {
	if a != 0 {
		return a
	}
	if b != 0 {
		return b
	}
	return 0o644
}

func pathKey(qp layeredfs.QualifiedPath) string {
	return qp.RootID + ":" + qp.Rel
}

// SourceOps counts what this promoter's previews and directory work did to the target roots.
func (pr *Promoter) SourceOps() *SourceOps { return pr.targets.ops }
