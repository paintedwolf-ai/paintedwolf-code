package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/workspace"
)

var (
	ErrPromotionDraftChanged    = errors.New("draft workspace changed after staging; source was preserved")
	ErrPromotionCleanupFailed   = errors.New("remove draft workspace")
	ErrPromotionRemovalConflict = errors.New("unexpected entry at promotion removal path; preserved")
	ErrPromotionInvalidPath     = errors.New("promotion work paths do not match the destination")
)

// PromotionEngine rolls durable promotion intents forward to completion.
type PromotionEngine struct {
	registry Registry
	initGit  func(context.Context, string) error
}

func NewPromotionEngine(registry Registry, initGit func(context.Context, string) error) *PromotionEngine {
	return &PromotionEngine{registry: registry, initGit: initGit}
}

// PromotionStepError is a phase failure recorded on the promotion intent. The
// intent keeps its phase and typed recovery code, so the failure is confined to
// that project.
type PromotionStepError struct {
	Phase PromotionPhase
	Code  PromotionRecoveryCode
	Err   error
}

func (e *PromotionStepError) Error() string { return e.Err.Error() }

func (e *PromotionStepError) Unwrap() error { return e.Err }

func (e *PromotionStepError) isConfinedStep() bool { return !isPromotionStoreFailure(e) }

type promotionStoreError struct {
	op  string
	err error
}

func (e *promotionStoreError) Error() string {
	return fmt.Sprintf("%s: %v", e.op, e.err)
}

func (e *promotionStoreError) Unwrap() error { return e.err }

func errorTreeAll(err error, allowBranch, allowLeaf func(error) bool) bool {
	if err == nil {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		parts := multi.Unwrap()
		if len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			if !errorTreeAll(part, allowBranch, allowLeaf) {
				return false
			}
		}
		return true
	}
	if allowBranch != nil && allowBranch(err) {
		return true
	}
	if inner := errors.Unwrap(err); inner != nil {
		return errorTreeAll(inner, allowBranch, allowLeaf)
	}
	return allowLeaf != nil && allowLeaf(err)
}

func isConfinedStepNode(err error) bool {
	node, ok := err.(interface{ isConfinedStep() bool })
	return ok && node.isConfinedStep()
}

func isRecoverableDeferralLeaf(err error) bool {
	return errors.Is(err, ErrProjectBusy) ||
		errors.Is(err, ErrMutationInProgress) ||
		errors.Is(err, ErrPromotionConflict) ||
		errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrPromotionNotFound)
}

// ClassifyPromotionRecoveryError reports whether err is wholly confined to a
// single project during recovery: every independent branch in err's unwrap tree
// must be either a confined *PromotionStepError or a recoverable deferral
// sentinel. A *PromotionStepError joined with any structural cause is classified
// as non-recoverable so recovery halts before draft cleanup.
func ClassifyPromotionRecoveryError(err error) (stepErr *PromotionStepError, recoverable bool) {
	if err == nil {
		return nil, false
	}
	if !errorTreeAll(err, isConfinedStepNode, isRecoverableDeferralLeaf) {
		return nil, false
	}
	_ = errors.As(err, &stepErr)
	return stepErr, true
}

func isWhollyExemptStoreError(err error) bool {
	return errorTreeAll(err, nil, func(e error) bool {
		return errors.Is(e, ErrPromotionPhase) || errors.Is(e, ErrPromotionNotFound) || errors.Is(e, ErrNotFound)
	})
}

func isWhollyExemptBookkeepingError(err error) bool {
	return errorTreeAll(err, nil, func(e error) bool {
		return errors.Is(e, ErrPromotionPhase) || errors.Is(e, ErrPromotionNotFound)
	})
}

func wrapPromotionStoreError(op string, err error) error {
	if err == nil {
		return nil
	}
	if isWhollyExemptStoreError(err) {
		return err
	}
	return &promotionStoreError{op: op, err: err}
}

func isPromotionStoreFailure(err error) bool {
	var storeErr *promotionStoreError
	return errors.As(err, &storeErr) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func promotionRecoveryCode(err error) PromotionRecoveryCode {
	switch {
	case errors.Is(err, ErrPromotionDraftChanged):
		return PromotionRecoveryDraftChanged
	case errors.Is(err, ErrPromotionDestinationNotEmpty):
		return PromotionRecoveryDestinationNotEmpty
	case errors.Is(err, ErrPromotionCleanupFailed):
		return PromotionRecoveryCleanupFailed
	case errors.Is(err, ErrPromotionRemovalConflict):
		return PromotionRecoveryRemovalConflict
	default:
		return PromotionRecoveryStepFailed
	}
}

// Create records a new intent before performing any filesystem mutation.
func (e *PromotionEngine) Create(ctx context.Context, projectID, destination string, initGit bool) (*Promotion, error) {
	if e == nil || e.registry == nil {
		return nil, fmt.Errorf("project registry not configured")
	}
	return e.registry.CreatePromotion(ctx, projectID, destination, initGit)
}

// Run resumes one promotion from its durable phase and returns only after cleanup.
func (e *PromotionEngine) Run(ctx context.Context, projectID string) (*Project, error) {
	for {
		promotion, err := e.registry.GetPromotion(ctx, projectID)
		if err != nil {
			return nil, err
		}
		var p *Project
		if promotion.CancelRequested {
			return e.Cancel(ctx, projectID)
		}
		if err = validatePromotionPaths(promotion); err == nil {
			switch promotion.Phase {
			case PromotionQueued:
				err = e.stage(ctx, promotion)
			case PromotionStaged:
				err = e.install(ctx, promotion)
			case PromotionInstalled:
				p, err = e.commit(ctx, promotion)
			case PromotionCommitted:
				p, err = e.cleanup(ctx, promotion)
			default:
				err = fmt.Errorf("%w: unknown phase %q", ErrPromotionPhase, promotion.Phase)
			}
		}
		if err != nil {
			return nil, e.recordStop(ctx, promotion, err)
		}
		if p != nil && p.Promotion == nil {
			return p, nil
		}
	}
}

// recordStop keeps the phase of a promotion that a step could not finish, with
// the reason, and returns the error its caller reports.
func (e *PromotionEngine) recordStop(ctx context.Context, promotion *Promotion, err error) error {
	var storeErr *promotionStoreError
	if errors.As(err, &storeErr) {
		return err
	}
	canceled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if canceled && !promotion.CancelRequested {
		return err
	}
	code := promotionRecoveryCode(err)
	if _, advErr := e.registry.RecordPromotionStop(
		context.WithoutCancel(ctx), promotion.ProjectID, promotion.Phase, code,
	); advErr != nil && !isWhollyExemptBookkeepingError(advErr) {
		return fmt.Errorf("record promotion failure (%w): %w", err, advErr)
	}
	if canceled {
		return err
	}
	return &PromotionStepError{Phase: promotion.Phase, Code: code, Err: err}
}

// Cancel removes an uncommitted intent and restores the chosen empty folder.
func (e *PromotionEngine) Cancel(ctx context.Context, projectID string) (*Project, error) {
	promotion, err := e.registry.GetPromotion(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if err := validatePromotionPaths(promotion); err != nil {
		return nil, err
	}
	if promotion.Phase == PromotionCommitted {
		return nil, fmt.Errorf("%w: committed promotion cannot be canceled", ErrPromotionPhase)
	}
	// Record the wish to cancel before moving any folder so later hooks and
	// restarts continue the cancel and never advance or commit the save.
	if !promotion.CancelRequested {
		updated, reqErr := e.registry.RequestPromotionCancel(context.WithoutCancel(ctx), projectID)
		if reqErr != nil {
			return nil, wrapPromotionStoreError("record promotion cancel", reqErr)
		}
		promotion = updated
	}
	switch promotion.Phase {
	case PromotionQueued:
		err = restoreDestinationAfterInterruptedStage(promotion)
		if err == nil {
			err = os.RemoveAll(promotion.StagePath)
		}
	case PromotionStaged, PromotionInstalled:
		err = rollbackInstall(ctx, promotion)
	default:
		return nil, fmt.Errorf("%w: unknown phase %q", ErrPromotionPhase, promotion.Phase)
	}
	if err != nil {
		return nil, e.recordStop(ctx, promotion, err)
	}
	return e.registry.CancelPromotion(context.WithoutCancel(ctx), projectID)
}

func (e *PromotionEngine) stage(ctx context.Context, promotion *Promotion) error {
	if err := restoreDestinationAfterInterruptedStage(promotion); err != nil {
		return err
	}
	if err := os.RemoveAll(promotion.StagePath); err != nil {
		return err
	}
	if err := workspace.CopyTreeExact(ctx, promotion.SourcePath, promotion.StagePath); err != nil {
		return fmt.Errorf("stage draft workspace: %w", err)
	}
	sourceDigest, err := workspace.TreeSHA256(ctx, promotion.SourcePath)
	if err != nil {
		return fmt.Errorf("hash draft workspace: %w", err)
	}
	stagedSourceDigest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
	if err != nil {
		return fmt.Errorf("hash staged workspace: %w", err)
	}
	if stagedSourceDigest != sourceDigest {
		return fmt.Errorf("draft workspace changed while it was staged")
	}
	if promotion.InitGit {
		if e.initGit == nil {
			return fmt.Errorf("git is not configured")
		}
		if err := e.initGit(ctx, promotion.StagePath); err != nil {
			return fmt.Errorf("initialize staged repository: %w", err)
		}
	}
	digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
	if err != nil {
		return fmt.Errorf("hash staged workspace: %w", err)
	}
	_, err = e.registry.AdvancePromotion(
		ctx, promotion.ProjectID, PromotionQueued, PromotionStaged, sourceDigest, digest, PromotionRecoveryNone,
	)
	return wrapPromotionStoreError("advance promotion to staged", err)
}

func (e *PromotionEngine) install(ctx context.Context, promotion *Promotion) error {
	stageExists, err := promotionPathExists(promotion.StagePath)
	if err != nil {
		return err
	}
	reservationExists, err := promotionPathExists(promotion.ReservationPath)
	if err != nil {
		return err
	}
	destinationExists, err := promotionPathExists(promotion.DestinationPath)
	if err != nil {
		return err
	}
	switch {
	case stageExists && !reservationExists && destinationExists:
		digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
		if err != nil {
			return err
		}
		if digest != promotion.ManifestSHA256 {
			return fmt.Errorf("staged workspace changed before install")
		}
		if _, err := resolvePromotionDestination(promotion.DestinationPath); err != nil {
			return err
		}
		if err := os.Rename(promotion.DestinationPath, promotion.ReservationPath); err != nil {
			return fmt.Errorf("reserve destination: %w", err)
		}
		if err := os.Rename(promotion.StagePath, promotion.DestinationPath); err != nil {
			_ = os.Rename(promotion.ReservationPath, promotion.DestinationPath)
			return fmt.Errorf("install staged workspace: %w", err)
		}
	case stageExists && reservationExists && !destinationExists:
		digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
		if err != nil {
			return err
		}
		if digest != promotion.ManifestSHA256 {
			return fmt.Errorf("staged workspace changed before install")
		}
		if err := os.Rename(promotion.StagePath, promotion.DestinationPath); err != nil {
			return fmt.Errorf("finish staged workspace install: %w", err)
		}
	case !stageExists && reservationExists && destinationExists:
		// The two renames completed before the durable phase advanced.
	case stageExists && reservationExists && destinationExists:
		return fmt.Errorf("promotion stage, reservation, and destination all exist")
	default:
		return fmt.Errorf("staged workspace is missing")
	}
	digest, err := workspace.TreeSHA256(ctx, promotion.DestinationPath)
	if err != nil {
		return err
	}
	if digest != promotion.ManifestSHA256 {
		return fmt.Errorf("installed workspace does not match staged manifest")
	}
	_, err = e.registry.AdvancePromotion(
		ctx, promotion.ProjectID, PromotionStaged, PromotionInstalled,
		promotion.SourceSHA256, digest, PromotionRecoveryNone,
	)
	return wrapPromotionStoreError("advance promotion to installed", err)
}

func (e *PromotionEngine) commit(ctx context.Context, promotion *Promotion) (*Project, error) {
	if err := verifyPromotionSource(ctx, promotion); err != nil {
		return nil, err
	}
	digest, err := workspace.TreeSHA256(ctx, promotion.DestinationPath)
	if err != nil {
		return nil, err
	}
	if digest != promotion.ManifestSHA256 {
		return nil, fmt.Errorf("installed workspace changed before commit")
	}
	p, err := e.registry.CommitPromotion(ctx, promotion.ProjectID)
	if err != nil {
		return nil, wrapPromotionStoreError("commit promotion", err)
	}
	return p, nil
}

func (e *PromotionEngine) cleanup(ctx context.Context, promotion *Promotion) (*Project, error) {
	p, err := e.registry.Get(ctx, promotion.ProjectID)
	if err != nil {
		return nil, wrapPromotionStoreError("load committed promotion project", err)
	}
	root, ok := rootByID(p.Roots, promotion.RootID)
	if !ok || root.Kind != RootKindAttached || !SamePath(root.Path, promotion.DestinationPath) {
		return nil, fmt.Errorf("committed promotion root does not match destination")
	}
	if err := e.removePromotedDraft(ctx, promotion); err != nil {
		return nil, err
	}
	if err := removeReservation(promotion.ReservationPath); err != nil {
		return nil, err
	}
	p.Promotion = nil
	if p.LeftoverDraft, err = leftoverDraft(p); err != nil {
		return nil, err
	}
	if err := e.registry.DeletePromotion(ctx, promotion.ProjectID); err != nil {
		return nil, wrapPromotionStoreError("delete promotion", err)
	}
	return p, nil
}

// removePromotedDraft persists the draft's directory identity, renames it out of
// place without overwriting any collision, verifies its files there, marks the
// move durable, then deletes only a removal directory whose live identity still
// matches the recorded one. Only the check after the rename permits deletion:
// before it, a file can still be saved at the old path. Both initial cleanup and
// crash recovery share one completion path. Anything at the old draft path after
// the verified move belongs to whoever put it there and stays.
func (e *PromotionEngine) removePromotedDraft(ctx context.Context, promotion *Promotion) error {
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	removal := promotedDraftRemovalPath(promotion.SourcePath)
	removalOwned, err := verifyOwnedRemovalDir(removal, promotion.DraftIdentity)
	if err != nil {
		return err
	}
	if !promotion.DraftMoved && !removalOwned {
		sourceExists, err := promotionPathExists(promotion.SourcePath)
		if err != nil || !sourceExists {
			return err
		}
		info, err := os.Lstat(promotion.SourcePath)
		if err != nil {
			return fmt.Errorf("inspect draft workspace: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return ErrPromotionDraftChanged
		}
		identityBefore, err := fspath.EntryIdentity(promotion.SourcePath)
		if err != nil {
			return fmt.Errorf("identify draft workspace: %w", err)
		}
		if strings.TrimSpace(promotion.DraftIdentity) != "" &&
			!fspath.SameEntryAcrossRestart(promotion.DraftIdentity, identityBefore) {
			return ErrPromotionRemovalConflict
		}
		if err := verifyDraftForRemoval(ctx, promotion, promotion.SourcePath); err != nil {
			return err
		}
		identityAfter, err := fspath.EntryIdentity(promotion.SourcePath)
		if err != nil {
			return fmt.Errorf("identify draft workspace: %w", err)
		}
		if !fspath.SameEntryAcrossRestart(identityBefore, identityAfter) {
			return ErrPromotionRemovalConflict
		}
		if strings.TrimSpace(promotion.DraftIdentity) == "" {
			if err := e.registry.RecordPromotionDraftIdentity(ctx, promotion.ProjectID, identityBefore); err != nil {
				return wrapPromotionStoreError("record promotion draft identity", err)
			}
			promotion.DraftIdentity = identityBefore
		}
		draftsDir := filepath.Dir(promotion.SourcePath)
		if err := fseffect.RenameGuarded(
			draftsDir,
			filepath.Base(promotion.SourcePath),
			filepath.Base(removal),
			promotion.DraftIdentity,
		); err != nil {
			if errors.Is(err, os.ErrExist) || errors.Is(err, fseffect.ErrPostcondition) {
				return fmt.Errorf("%w: %w", ErrPromotionRemovalConflict, err)
			}
			return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
		}
		removalOwned, err = verifyOwnedRemovalDir(removal, promotion.DraftIdentity)
		if err != nil {
			return err
		}
		if !removalOwned {
			return ErrPromotionRemovalConflict
		}
	}
	if !promotion.DraftMoved {
		if err := verifyDraftForRemoval(ctx, promotion, removal); err != nil {
			return errors.Join(err, restoreMovedDraft(promotion, removal))
		}
		if err := e.registry.MarkPromotionDraftMoved(ctx, promotion.ProjectID); err != nil {
			return wrapPromotionStoreError("mark promotion draft moved", err)
		}
		promotion.DraftMoved = true
	}
	if removalOwned {
		owned, err := verifyOwnedRemovalDir(removal, promotion.DraftIdentity)
		if err != nil {
			return err
		}
		if !owned {
			return ErrPromotionRemovalConflict
		}
		if err := bloblifecycle.RemoveTree(dataDir, removal); err != nil {
			return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
		}
	}
	return nil
}

// restoreMovedDraft puts a draft that must not be deleted back in its place.
// Whatever occupies that place meanwhile stays, and so does the moved draft.
func restoreMovedDraft(promotion *Promotion, removal string) error {
	if err := fseffect.RenameGuarded(
		filepath.Dir(promotion.SourcePath),
		filepath.Base(removal),
		filepath.Base(promotion.SourcePath),
		promotion.DraftIdentity,
	); err != nil {
		return fmt.Errorf("restore moved draft: %w", err)
	}
	return nil
}

func verifyOwnedRemovalDir(path, recordedIdentity string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect promotion removal path: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, ErrPromotionRemovalConflict
	}
	if strings.TrimSpace(recordedIdentity) == "" {
		return false, ErrPromotionRemovalConflict
	}
	currentIdentity, err := fspath.EntryIdentity(path)
	if err != nil {
		return false, fmt.Errorf("identify promotion removal path: %w", err)
	}
	if !fspath.SameEntryAcrossRestart(recordedIdentity, currentIdentity) {
		return false, ErrPromotionRemovalConflict
	}
	return true, nil
}

const promotedDraftRemovalSuffix = ".paintedwolf-promote-removal"

func promotedDraftRemovalPath(source string) string {
	return filepath.Clean(source) + promotedDraftRemovalSuffix
}

func verifyPromotionSource(ctx context.Context, promotion *Promotion) error {
	return verifyDraftAt(ctx, promotion, promotion.SourcePath)
}

// verifyDraftForRemoval reports a draft it cannot read as a failed cleanup: by
// then the project already works in the chosen folder.
func verifyDraftForRemoval(ctx context.Context, promotion *Promotion, path string) error {
	err := verifyDraftAt(ctx, promotion, path)
	if err == nil || errors.Is(err, ErrPromotionDraftChanged) || isPromotionStoreFailure(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
}

func verifyDraftAt(ctx context.Context, promotion *Promotion, path string) error {
	digest, err := workspace.TreeSHA256(ctx, path)
	if err != nil {
		return fmt.Errorf("hash draft workspace: %w", err)
	}
	if digest != promotion.SourceSHA256 {
		return ErrPromotionDraftChanged
	}
	return nil
}

func promotionPaths(projectID, destination string) (string, string) {
	id := strings.TrimSpace(projectID)
	return destination + ".paintedwolf-promote-" + id + ".stage",
		destination + ".paintedwolf-promote-" + id + ".reservation"
}

func validatePromotionPaths(promotion *Promotion) error {
	if promotion == nil || strings.TrimSpace(promotion.ProjectID) == "" {
		return fmt.Errorf("%w: promotion identity is required", ErrPromotionInvalidPath)
	}
	wantStage, wantReservation := promotionPaths(promotion.ProjectID, promotion.DestinationPath)
	if filepath.Clean(promotion.StagePath) != filepath.Clean(wantStage) ||
		filepath.Clean(promotion.ReservationPath) != filepath.Clean(wantReservation) {
		return ErrPromotionInvalidPath
	}
	return nil
}

func restoreDestinationAfterInterruptedStage(promotion *Promotion) error {
	reservationExists, err := promotionPathExists(promotion.ReservationPath)
	if err != nil {
		return err
	}
	if !reservationExists {
		return nil
	}
	destinationExists, err := promotionPathExists(promotion.DestinationPath)
	if err != nil {
		return err
	}
	if destinationExists {
		return fmt.Errorf("both promotion destination and reservation exist")
	}
	if err := os.Rename(promotion.ReservationPath, promotion.DestinationPath); err != nil {
		return fmt.Errorf("restore promotion destination: %w", err)
	}
	return nil
}

// rollbackInstall returns the chosen folder to its state before the install. It
// goes on from whatever an interrupted install or rollback left on disk. Files
// in the prepared copy that the host did not write are kept and named, and do
// not block putting the chosen folder back.
func rollbackInstall(ctx context.Context, promotion *Promotion) error {
	stageExists, err := promotionPathExists(promotion.StagePath)
	if err != nil {
		return err
	}
	reservationExists, err := promotionPathExists(promotion.ReservationPath)
	if err != nil {
		return err
	}
	// The original folder waits at the reservation from the first rename of the
	// install until the chosen folder is put back.
	if reservationExists {
		destinationExists, err := promotionPathExists(promotion.DestinationPath)
		if err != nil {
			return err
		}
		if stageExists && destinationExists {
			return fmt.Errorf("installed promotion cannot restore its destination")
		}
		if destinationExists {
			if err := os.Rename(promotion.DestinationPath, promotion.StagePath); err != nil {
				return fmt.Errorf("uninstall promoted workspace: %w", err)
			}
			stageExists = true
		}
		if err := os.Rename(promotion.ReservationPath, promotion.DestinationPath); err != nil {
			if destinationExists {
				return errors.Join(fmt.Errorf("restore chosen folder: %w", err), os.Rename(promotion.StagePath, promotion.DestinationPath))
			}
			return fmt.Errorf("restore chosen folder: %w", err)
		}
	}
	if !stageExists {
		return nil
	}
	if err := verifyUninstalled(ctx, promotion); err != nil {
		return err
	}
	if err := os.RemoveAll(promotion.StagePath); err != nil {
		return fmt.Errorf("remove canceled stage: %w", err)
	}
	return nil
}

// verifyUninstalled checks the workspace once it left the chosen folder, so a
// file saved there until then is not deleted with it.
func verifyUninstalled(ctx context.Context, promotion *Promotion) error {
	digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
	if err != nil {
		return fmt.Errorf("hash uninstalled workspace: %w", err)
	}
	if digest != promotion.ManifestSHA256 {
		return fmt.Errorf("prepared workspace changed; it was preserved")
	}
	return nil
}

func removeReservation(path string) error {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != ".DS_Store" {
			return fmt.Errorf("%w: promotion reservation", ErrPromotionDestinationNotEmpty)
		}
		if err := os.Remove(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func promotionPathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("inspect promotion path %q: %w", path, err)
}
