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
	Xattrs          map[string][]byte       `json:"-"`
	Path            layeredfs.QualifiedPath `json:"path"`
	Kind            layeredfs.EntryKind     `json:"kind"`
	Mode            fs.FileMode             `json:"mode,omitempty"`
	Size            int64                   `json:"size,omitempty"`
	ModTime         time.Time               `json:"mod_time,omitempty"`
	SHA256          string                  `json:"sha256,omitempty"`
	LinkTarget      string                  `json:"link_target,omitempty"`
	DirectorySHA256 string                  `json:"directory_sha256,omitempty"`
	DirEmpty        bool                    `json:"dir_empty,omitempty"`
	ExactName       bool                    `json:"exact_name,omitempty"`
	// Unreadable is an entry whose permissions shut this user out, so its content is not known. A
	// path in a folder like that has no kind either.
	Unreadable bool `json:"unreadable,omitempty"`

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
	Path         layeredfs.QualifiedPath `json:"path"`
	Action       PlannedActionKind       `json:"action"`
	Mode         fs.FileMode             `json:"mode,omitempty"`
	MergedBytes  []byte                  `json:"merged_bytes,omitempty"`
	MergedSHA256 string                  `json:"merged_sha256,omitempty"`
	// Source holds the content when it is neither in memory nor in the checkpoint's store.
	Source            ContentSource            `json:"-"`
	LinkTarget        string                   `json:"link_target,omitempty"`
	HardLinkGroup     string                   `json:"hard_link_group,omitempty"`
	HardLinkSource    *layeredfs.QualifiedPath `json:"hard_link_source,omitempty"`
	Xattrs            map[string][]byte        `json:"xattrs,omitempty"`
	DirectoryReplaced bool                     `json:"directory_replaced,omitempty"`
}

// PromotionPreview binds planned changes, conflicts, and verification obligations
// to a specific immutable CheckpointID and observed target state.
type PromotionPreview struct {
	PreviewID           string                       `json:"preview_id"`
	CheckpointID        string                       `json:"checkpoint_id"`
	BranchCheckpointID  string                       `json:"branch_checkpoint_id,omitempty"`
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
	DroppedPaths         []layeredfs.QualifiedPath `json:"dropped_paths,omitempty"`
	RequiresVerification bool                      `json:"requires_verification"`
	CreatedAt            time.Time                 `json:"created_at"`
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
	// ApprovedWritePaths are exact-path write approvals for this chat that open
	// key-material or credential-stores targets. Host storage stays closed.
	ApprovedWritePaths []string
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
	return &Promoter{cfg: cfg, targets: &promotionTargets{store: cfg.Store, roots: cfg.TargetRoots}}, nil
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
		StaleSourceWarnings:  landing.warnings,
		PlannedChanges:       landing.planned,
		Conflicts:            landing.conflicts,
		Kept:                 landing.kept.unchosen,
		DroppedPaths:         landing.dropped,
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

func pathKey(qp layeredfs.QualifiedPath) string {
	return qp.RootID + ":" + qp.Rel
}

// SourceCheckpointID names the branch's own checkpoint for freshness checks.
// For a stacked preview this is the child checkpoint ID while CheckpointID is the composed manifest ID.
func (p *PromotionPreview) SourceCheckpointID() string {
	if p == nil {
		return ""
	}
	if p.BranchCheckpointID != "" {
		return p.BranchCheckpointID
	}
	return p.CheckpointID
}
