package project

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/workspace"
)

var (
	ErrPromotionDraftChanged  = errors.New("draft workspace changed after staging; source was preserved")
	ErrPromotionCleanupFailed = errors.New("remove draft workspace")
	ErrPromotionInvalidPath   = errors.New("promotion work paths do not match the destination")
)

// PromotionEngine rolls durable promotion intents forward to completion.
type PromotionEngine struct {
	registry   Registry
	initGit    func(context.Context, string) error
	files      promotionFiles
	stageHooks *stageTestHooks
}

// promotionFiles are the steps that decide whether the copy survives a power
// loss. A phase is recorded only once the files it stands for are on the disk.
type promotionFiles interface {
	// FlushTree makes a complete tree stable.
	FlushTree(ctx context.Context, path string) error
	// FlushFolder makes the names in one folder stable.
	FlushFolder(path string) error
	Rename(from, to string) error
}

type diskPromotionFiles struct{}

func (diskPromotionFiles) FlushTree(ctx context.Context, path string) error {
	return workspace.FlushTree(ctx, path)
}

func (diskPromotionFiles) FlushFolder(path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	return errors.Join(fseffect.SyncDirectory(root, "."), root.Close())
}

func (diskPromotionFiles) Rename(from, to string) error { return os.Rename(from, to) }

func NewPromotionEngine(registry Registry, initGit func(context.Context, string) error) *PromotionEngine {
	return &PromotionEngine{registry: registry, initGit: initGit, files: diskPromotionFiles{}}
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
	if ctx.Err() != nil {
		// The engine ends. The step itself has not failed.
		err = errors.Join(ctx.Err(), err)
	}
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
		err = e.restoreDestinationAfterInterruptedStage(promotion)
		if err == nil {
			err = verifySourceFolderForPreparedCopy(promotion)
		}
		if err == nil {
			err = e.removePreparedCopy(ctx, promotion)
		}
	case PromotionStaged, PromotionInstalled:
		err = e.rollbackInstall(ctx, promotion)
	default:
		return nil, fmt.Errorf("%w: unknown phase %q", ErrPromotionPhase, promotion.Phase)
	}
	if err == nil {
		if flushErr := e.files.FlushFolder(filepath.Dir(promotion.DestinationPath)); flushErr != nil {
			err = fmt.Errorf("flush the folder of the canceled promotion: %w", flushErr)
		}
	}
	if err != nil {
		return nil, e.recordStop(ctx, promotion, err)
	}
	p, err := e.registry.CancelPromotion(context.WithoutCancel(ctx), projectID)
	if err != nil {
		return nil, wrapPromotionStoreError("cancel promotion", err)
	}
	clearStageRecord(promotion)
	return p, nil
}

func (e *PromotionEngine) stage(ctx context.Context, promotion *Promotion) error {
	if err := e.restoreDestinationAfterInterruptedStage(promotion); err != nil {
		return err
	}
	entries, rootMode, err := workspace.PlanTreeExact(ctx, promotion.SourcePath)
	if err != nil {
		return fmt.Errorf("plan draft workspace: %w", err)
	}
	if err := e.removePreparedCopy(ctx, promotion); err != nil {
		return err
	}
	manifest, state, recorder, err := recordStagePlan(promotion, entries, e.stageHooks)
	if err != nil {
		return err
	}
	if err := workspace.CopyTreeExact(ctx, promotion.SourcePath, promotion.StagePath, manifest.Entries, rootMode, recorder); err != nil {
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
		if err := e.stageGitInit(ctx, promotion, state); err != nil {
			return err
		}
	}
	digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
	if err != nil {
		return fmt.Errorf("hash staged workspace: %w", err)
	}
	if err := e.files.FlushTree(ctx, promotion.StagePath); err != nil {
		return fmt.Errorf("flush staged workspace: %w", err)
	}
	if err := e.files.FlushFolder(filepath.Dir(promotion.StagePath)); err != nil {
		return fmt.Errorf("flush the folder of the staged workspace: %w", err)
	}
	_, err = e.registry.AdvancePromotion(
		ctx, promotion.ProjectID, PromotionQueued, PromotionStaged, sourceDigest, digest, PromotionRecoveryNone,
	)
	if err == nil {
		clearStageRecord(promotion)
	}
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
			markStageRemovalRefused(promotion, e.stageHooks)
			return fmt.Errorf("staged workspace changed before install")
		}
		if _, err := resolvePromotionDestination(promotion.DestinationPath); err != nil {
			return err
		}
		if err := e.files.Rename(promotion.DestinationPath, promotion.ReservationPath); err != nil {
			return fmt.Errorf("reserve destination: %w", err)
		}
		if err := e.files.Rename(promotion.StagePath, promotion.DestinationPath); err != nil {
			_ = e.files.Rename(promotion.ReservationPath, promotion.DestinationPath)
			return fmt.Errorf("install staged workspace: %w", err)
		}
	case stageExists && reservationExists && !destinationExists:
		digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
		if err != nil {
			return err
		}
		if digest != promotion.ManifestSHA256 {
			markStageRemovalRefused(promotion, e.stageHooks)
			return fmt.Errorf("staged workspace changed before install")
		}
		if err := e.files.Rename(promotion.StagePath, promotion.DestinationPath); err != nil {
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
	if err := e.files.FlushFolder(filepath.Dir(promotion.DestinationPath)); err != nil {
		return fmt.Errorf("flush the folder of the installed workspace: %w", err)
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
	identity, err := fspath.EntryIdentity(promotion.DestinationPath)
	if err != nil {
		return nil, fmt.Errorf("identify installed workspace: %w", err)
	}
	digest, err := workspace.TreeSHA256(ctx, promotion.DestinationPath)
	if err != nil {
		return nil, err
	}
	if digest != promotion.ManifestSHA256 {
		return nil, fmt.Errorf("installed workspace changed before commit")
	}
	p, err := e.registry.CommitPromotion(ctx, promotion.ProjectID, identity)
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
	if err := removePromotedDraft(ctx, promotion); err != nil {
		return nil, err
	}
	if gone, err := removeIfEmpty(promotion.ReservationPath); err != nil {
		return nil, err
	} else if !gone {
		return nil, fmt.Errorf("%w: %s", ErrPromotionDestinationNotEmpty, promotion.ReservationPath)
	}
	p.Promotion = nil
	if p.LeftoverDraft, err = leftoverDraft(ctx, p); err != nil {
		return nil, err
	}
	if err := e.registry.DeletePromotion(ctx, promotion.ProjectID); err != nil {
		return nil, wrapPromotionStoreError("delete promotion", err)
	}
	return p, nil
}

// removePromotedDraft removes the draft once the project works in its folder.
// It moves the draft aside first, so that nothing is saved into it by its path
// any more, and removes it there only as it was copied. A first run and a restart
// do the same. What was changed, or put there by somebody else, stays: the save
// has ended all the same, and leftoverDraft names it.
func removePromotedDraft(ctx context.Context, promotion *Promotion) error {
	moved := promotedDraftRemovalPath(promotion.SourcePath)
	movedGone, movedErr := removeIfEmpty(moved)
	sourceGone, sourceErr := removeIfEmpty(promotion.SourcePath)
	if err := errors.Join(movedErr, sourceErr); err != nil {
		return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	if movedGone && sourceGone {
		return nil
	}
	if err := requireInstalledFolder(promotion); err != nil {
		return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	if !movedGone {
		gone, err := removeUnchangedDraft(ctx, promotion, moved)
		if err != nil || !gone || sourceGone {
			return err
		}
	}
	identity, err := unchangedDraft(ctx, promotion, promotion.SourcePath)
	if err != nil || identity == "" {
		return err
	}
	if err := fseffect.RenameGuarded(
		filepath.Dir(promotion.SourcePath),
		filepath.Base(promotion.SourcePath),
		filepath.Base(moved),
		identity,
	); err != nil {
		return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	_, err = removeUnchangedDraft(ctx, promotion, moved)
	return err
}

// requireInstalledFolder refuses unless the folder the save installed is there
// with something in it. Until then the draft may be the only copy. On a file
// system that numbers its folders anew at each mount, the draft stays.
func requireInstalledFolder(promotion *Promotion) error {
	identity, err := fspath.EntryIdentity(promotion.DestinationPath)
	if err != nil {
		return fmt.Errorf("identify saved folder: %w", err)
	}
	if !fspath.SameEntryAcrossRestart(promotion.DestinationIdentity, identity) {
		return fmt.Errorf("another entry is in place of the saved folder %s", promotion.DestinationPath)
	}
	empty, err := dirIsEmpty(promotion.DestinationPath)
	if err != nil {
		return fmt.Errorf("read saved folder: %w", err)
	}
	if empty {
		return fmt.Errorf("saved folder %s was emptied", promotion.DestinationPath)
	}
	return nil
}

func removeUnchangedDraft(ctx context.Context, promotion *Promotion, path string) (gone bool, err error) {
	identity, err := unchangedDraft(ctx, promotion, path)
	if err != nil || identity == "" {
		return false, err
	}
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	if err := bloblifecycle.RemoveTree(dataDir, path); err != nil {
		return false, fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	return true, nil
}

// unchangedDraft returns the identity of the folder at path if it holds the draft
// as it was copied, and none if it holds something else. A draft it cannot read
// is a failed cleanup.
func unchangedDraft(ctx context.Context, promotion *Promotion, path string) (identity string, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	if !info.IsDir() {
		return "", nil
	}
	identity, err = fspath.EntryIdentity(path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	err = verifyDraftAt(ctx, promotion, path)
	switch {
	case errors.Is(err, ErrPromotionDraftChanged):
		return "", nil
	case err != nil && !isPromotionStoreFailure(err):
		return "", fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	return identity, err
}

const promotedDraftRemovalSuffix = ".paintedwolf-promote-removal"

func promotedDraftRemovalPath(source string) string {
	return filepath.Clean(source) + promotedDraftRemovalSuffix
}

func verifyPromotionSource(ctx context.Context, promotion *Promotion) error {
	return verifyDraftAt(ctx, promotion, promotion.SourcePath)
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

func (e *PromotionEngine) restoreDestinationAfterInterruptedStage(promotion *Promotion) error {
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
	if err := e.files.Rename(promotion.ReservationPath, promotion.DestinationPath); err != nil {
		return fmt.Errorf("restore promotion destination: %w", err)
	}
	if err := e.files.FlushFolder(filepath.Dir(promotion.DestinationPath)); err != nil {
		return fmt.Errorf("flush the folder of the restored destination: %w", err)
	}
	return nil
}

// rollbackInstall returns the chosen folder to its state before the install. It
// goes on from whatever an interrupted install or rollback left on disk. Files
// in the prepared copy that the host did not write are kept and named, and do
// not block putting the chosen folder back.
func (e *PromotionEngine) rollbackInstall(ctx context.Context, promotion *Promotion) error {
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
			if err := e.files.Rename(promotion.DestinationPath, promotion.StagePath); err != nil {
				return fmt.Errorf("uninstall promoted workspace: %w", err)
			}
			stageExists = true
		}
		if err := e.files.Rename(promotion.ReservationPath, promotion.DestinationPath); err != nil {
			if destinationExists {
				return errors.Join(fmt.Errorf("restore chosen folder: %w", err), e.files.Rename(promotion.StagePath, promotion.DestinationPath))
			}
			return fmt.Errorf("restore chosen folder: %w", err)
		}
	}
	// Only when neither reservation nor prepared copy exists may the saved copy
	// still lie in the chosen folder. In every other state the cancel finishes
	// even if the user deleted or replaced the empty chosen folder.
	if !reservationExists && !stageExists {
		return requireChosenFolderRestored(promotion)
	}
	if !stageExists {
		return nil
	}
	return e.removePreparedCopy(ctx, promotion)
}

// requireChosenFolderRestored confirms that the chosen empty folder from before
// the first rename is back in its place. If it is missing or another entry
// stands there, the cancel stops, keeping the record and files.
func requireChosenFolderRestored(promotion *Promotion) error {
	if promotion.DestinationIdentity == "" {
		return requireEmptyChosenFolder(promotion.DestinationPath)
	}
	identity, err := fspath.EntryIdentity(promotion.DestinationPath)
	if err != nil {
		return fmt.Errorf("chosen folder %s is not in place: %w", promotion.DestinationPath, err)
	}
	if !fspath.SameEntryAcrossRestart(promotion.DestinationIdentity, identity) {
		return fmt.Errorf("chosen folder %s is not back in place; its contents were preserved", promotion.DestinationPath)
	}
	return nil
}

func requireEmptyChosenFolder(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("chosen folder %s is not in place: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("chosen folder %s is not a directory; its contents were preserved", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("read chosen folder %s: %w", path, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("chosen folder %s is not empty; its contents were preserved", path)
	}
	return nil
}

func verifySourceFolderForPreparedCopy(promotion *Promotion) error {
	stageExists, err := promotionPathExists(promotion.StagePath)
	if err != nil {
		return err
	}
	if !stageExists {
		return nil
	}
	f, err := os.Open(promotion.SourcePath)
	if err != nil {
		return fmt.Errorf("draft workspace %s is not readable: %w", promotion.SourcePath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("inspect draft workspace %s: %w", promotion.SourcePath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("draft workspace %s is not a directory", promotion.SourcePath)
	}
	if _, err := f.ReadDir(1); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read draft workspace %s: %w", promotion.SourcePath, err)
	}
	return nil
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
