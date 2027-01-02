// Package project manages chat-first project workspaces for the local sidecar.
package project

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
)

var (
	ErrNotFound           = errors.New("project not found")
	ErrRootNotFound       = errors.New("project root not found")
	ErrInvalidPath        = errors.New("invalid project path")
	ErrPathNotFound       = errors.New("project path does not exist")
	ErrNotDirectory       = errors.New("project path is not a directory")
	ErrDuplicateRoot      = errors.New("duplicate project root path")
	ErrInvalidName        = errors.New("invalid project name")
	ErrDraftRootImmutable = errors.New("draft workspace root is immutable")
	ErrRootBusy           = errors.New("project root has active dependents")
	ErrProjectBusy        = errors.New("project has active work")
	// ErrReservedProjectShape refuses a reserved create that is not an empty draft.
	ErrReservedProjectShape = errors.New("a reserved project must be an empty draft")
	// ErrDraftWorkspaceOccupied reports unexpected content at a reserved draft path.
	ErrDraftWorkspaceOccupied = errors.New("the reserved draft workspace already holds other content")
)

// RootKind distinguishes attached folders, the engine-managed draft workspace,
// and the namespace for files beyond every folder.
type RootKind string

const (
	RootKindAttached RootKind = "attached"
	RootKindDraft    RootKind = "draft"
	RootKindOutside  RootKind = "outside"
)

// Root is a folder attached to a project workspace.
type Root struct {
	ID            string
	ProjectID     string
	Path          string
	Label         string
	Variable      string
	IsPrimary     bool
	GitRemoteHash string
	AddedAt       time.Time
	Kind          RootKind
}

// Incarnation names this root's current life. It stays the same while other
// roots come and go, and changes when the root is attached again or repointed.
func (r Root) Incarnation() string {
	sum := sha256.Sum256([]byte(r.ID + "\x00" + r.Path))
	return hex.EncodeToString(sum[:8])
}

// RootChange is the atomic result of one root-membership transition.
type RootChange struct {
	Before             *Project
	After              *Project
	Added              *Root
	Removed            *Root
	Changed            bool
	RootContextChanged bool
}

// PromotionPhase is the durable position of a draft-to-folder transition.
type PromotionPhase string

const (
	PromotionQueued    PromotionPhase = "queued"
	PromotionStaged    PromotionPhase = "staged"
	PromotionInstalled PromotionPhase = "installed"
	PromotionCommitted PromotionPhase = "committed"
)

// PromotionRecoveryCode is the typed recovery state recorded when a promotion
// step stops and keeps its durable phase.
type PromotionRecoveryCode string

const (
	PromotionRecoveryNone                PromotionRecoveryCode = ""
	PromotionRecoveryDraftChanged        PromotionRecoveryCode = "draft_changed"
	PromotionRecoveryDestinationNotEmpty PromotionRecoveryCode = "destination_not_empty"
	PromotionRecoveryCleanupFailed       PromotionRecoveryCode = "cleanup_failed"
	PromotionRecoveryStepFailed          PromotionRecoveryCode = "step_failed"
)

// PromotionWait is what a promotion waits for while its project is in use.
type PromotionWait string

const (
	PromotionWaitNone    PromotionWait = ""
	PromotionWaitChat    PromotionWait = "chat"
	PromotionWaitWorker  PromotionWait = "worker"
	PromotionWaitChanges PromotionWait = "changes"
	PromotionWaitCommand PromotionWait = "command"
	// PromotionWaitInUse is a use that the refusal does not name.
	PromotionWaitInUse PromotionWait = "in_use"
)

// PromotionOutcome is how the last run of a promotion ended without a stored
// step. It lasts as long as the engine, whose next start runs every promotion.
type PromotionOutcome struct {
	StoreFailed bool
	WaitingFor  PromotionWait
}

// Promotion is a restart-safe draft-to-folder transition intent.
type Promotion struct {
	ID              string
	ProjectID       string
	RootID          string
	SourcePath      string
	DestinationPath string
	StagePath       string
	ReservationPath string
	InitGit         bool
	Phase           PromotionPhase
	SourceSHA256    string
	ManifestSHA256  string
	// DestinationIdentity names the chosen empty folder before commit so cancel
	// can confirm it is back in place, and names the installed folder from
	// commit on so cleanup never removes the only copy.
	DestinationIdentity string
	CancelRequested     bool
	RecoveryCode        PromotionRecoveryCode
	Outcome             PromotionOutcome
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// WaitingFor returns what the promotion waits for, derived from the row first:
// once cancel is requested, no wait to save exists.
func (p *Promotion) WaitingFor() PromotionWait {
	if p == nil || p.CancelRequested {
		return PromotionWaitNone
	}
	return p.Outcome.WaitingFor
}

// Project is a materialized chat workspace.
type Project struct {
	SourceBranch sourcebranch.ID
	RootBranches map[string]sourcebranch.ID
	ID           string
	Name         string // empty when unset (wire null)
	Roots        []Root
	// Outside is the namespace for files beyond every root; it is never in Roots.
	Outside            Root
	outsideReadBinding projectroot.OutsideBinding
	RootsGeneration    int
	// TrustEnabled is surface id → enabled. Missing key means on.
	TrustEnabled map[string]bool
	// TrustSeen holds read summaries; file bytes live in the trust baseline store.
	TrustSeen    map[string]SeenRecord
	SessionCount int
	Starred      bool
	IsDraft      bool
	Promotion    *Promotion
	// LeftoverDraft is a folder where a save to a folder may have left files.
	LeftoverDraft      string
	CoverArtifactID    string
	CoverRootSessionID string
	CoverSource        string
	CoverUpdatedAt     *time.Time
	LastActivityAt     *time.Time
	LastOpenedAt       time.Time
	CreatedAt          time.Time
	// Fault is why the stored project cannot be opened. Only List and
	// GetForRemoval return such a project: its folders still count as attached,
	// and it can still be removed.
	Fault string
}

// CreateParams materializes a project on first user submit.
type CreateParams struct {
	Name  string
	Roots []AttachRootParams
	// Draft marks the project as an unsaved draft until the user promotes it.
	Draft bool
}

// AttachRootParams attaches one folder root.
type AttachRootParams struct {
	Path      string
	Label     string
	IsPrimary *bool
}

// PatchRootParams updates an attached folder root.
type PatchRootParams struct {
	IsPrimary *bool
	Label     *string
}

// PatchParams applies one project metadata mutation set atomically.
type PatchParams struct {
	Name    *string
	Starred *bool
}

// Registry tracks persisted project workspaces.
type Registry interface {
	MutationEventsOutboxed() bool
	Create(ctx context.Context, params CreateParams) (*Project, error)
	CreateReserved(ctx context.Context, id string, params CreateParams, commit func(context.Context, *sql.Tx) error) (*Project, error)
	Get(ctx context.Context, id string) (*Project, error)
	List(ctx context.Context) ([]Project, error)
	Patch(ctx context.Context, id string, params PatchParams) (*Project, error)
	UpdateNameIfUnset(ctx context.Context, id, name string) (bool, error)
	CreatePromotion(ctx context.Context, projectID, destPath string, initGit bool) (*Promotion, error)
	GetPromotion(ctx context.Context, projectID string) (*Promotion, error)
	PromotingProjects(ctx context.Context) ([]string, error)
	AdvancePromotion(ctx context.Context, projectID string, from, to PromotionPhase, sourceSHA256, manifestSHA256 string, recoveryCode PromotionRecoveryCode) (*Promotion, error)
	RequestPromotionCancel(ctx context.Context, projectID string) (*Promotion, error)
	RecordPromotionStop(ctx context.Context, projectID string, phase PromotionPhase, recoveryCode PromotionRecoveryCode) (*Promotion, error)
	SetPromotionOutcome(projectID string, outcome PromotionOutcome)
	CommitPromotion(ctx context.Context, projectID, destinationIdentity string) (*Project, error)
	DeletePromotion(ctx context.Context, projectID string) error
	CancelPromotion(ctx context.Context, projectID string) (*Project, error)
	TouchLastOpened(ctx context.Context, id string) (movedToFront bool, err error)
	RootHolder
	AttachRoot(ctx context.Context, id string, params AttachRootParams) (*RootChange, error)
	DetachRoot(ctx context.Context, id, rootID string) (*RootChange, error)
	PatchRoot(ctx context.Context, id, rootID string, params PatchRootParams) (*RootChange, error)
	Delete(ctx context.Context, id string) error
	// SetCover binds a rendered artifact to the project card.
	SetCover(ctx context.Context, id, artifactID, rootSessionID, source string, updatedAt time.Time) (*Project, error)
	ReadTrustBaseline(ctx context.Context, id string) (map[string]SeenRecord, error)
	// MarkTrustSeen replaces the complete read baseline if its captured state is still current.
	MarkTrustSeen(ctx context.Context, id string, expected *Project, seen map[string]SeenRecord) (*Project, error)
	// SetTrustEnabled merges partial surface id → enabled into the project map.
	SetTrustEnabled(ctx context.Context, id string, updates map[string]bool) (*Project, error)
}

// AttachedPrimaryPath returns the primary root path as the person attached it,
// whether or not agents work there.
func AttachedPrimaryPath(p *Project) string {
	if p == nil {
		return ""
	}
	for _, r := range p.Roots {
		if r.IsPrimary {
			return r.Path
		}
	}
	return ""
}

// PrimaryRootPath returns the agents' primary root path.
func PrimaryRootPath(p *Project) string {
	if roots := ObservationRoots(p); len(roots) > 0 && roots[0].IsPrimary {
		return roots[0].Path
	}
	return ""
}

// FindByRootPath returns the most recently opened project containing a resolved root,
// preferring single-root matches over multi-root matches.
func FindByRootPath(list []Project, resolved string) *Project {
	matches := FindAllByRootPath(list, resolved)
	if len(matches) == 0 {
		return nil
	}
	for i := range list {
		if list[i].ID == matches[0].ID {
			return &list[i]
		}
	}
	return &matches[0]
}

func cloneProject(p *Project) *Project {
	if p == nil {
		return nil
	}
	out := *p
	if len(p.Roots) > 0 {
		out.Roots = append([]Root(nil), p.Roots...)
	}
	if len(p.TrustEnabled) > 0 {
		out.TrustEnabled = make(map[string]bool, len(p.TrustEnabled))
		for k, v := range p.TrustEnabled {
			out.TrustEnabled[k] = v
		}
	} else {
		out.TrustEnabled = nil
	}
	if len(p.TrustSeen) > 0 {
		out.TrustSeen = make(map[string]SeenRecord, len(p.TrustSeen))
		for k, v := range p.TrustSeen {
			out.TrustSeen[k] = cloneSeenRecord(v)
		}
	} else {
		out.TrustSeen = nil
	}
	if p.Promotion != nil {
		promotion := *p.Promotion
		out.Promotion = &promotion
	}
	return &out
}
