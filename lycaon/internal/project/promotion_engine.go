package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	RenameGuarded(from, to, identity string) error
	MoveDraft(from, to, identity string) error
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

func (diskPromotionFiles) RenameGuarded(from, to, identity string) error {
	return fseffect.RenameGuarded(filepath.Dir(from), filepath.Base(from), filepath.Base(to), identity)
}

func (diskPromotionFiles) MoveDraft(from, to, identity string) error {
	return fseffect.RenameGuarded(filepath.Dir(from), filepath.Base(from), filepath.Base(to), identity)
}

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

func isConfinedNode(err error) bool {
	if _, unreadable := err.(*UnreadableProjectError); unreadable {
		return true
	}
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
// must be a confined *PromotionStepError, an *UnreadableProjectError or a
// recoverable deferral sentinel. A *PromotionStepError joined with any structural cause is classified
// as non-recoverable so recovery halts before draft cleanup.
func ClassifyPromotionRecoveryError(err error) (stepErr *PromotionStepError, recoverable bool) {
	if err == nil {
		return nil, false
	}
	if !errorTreeAll(err, isConfinedNode, isRecoverableDeferralLeaf) {
		return nil, false
	}
	_ = errors.As(err, &stepErr)
	return stepErr, true
}

// PromotionStoreFailed reports whether a promotion ended because its stored
// record could not be used, not because a step failed or has to wait.
func PromotionStoreFailed(err error) bool {
	if err == nil {
		return false
	}
	var unreadable *UnreadableProjectError
	if errors.As(err, &unreadable) {
		return true
	}
	_, confined := ClassifyPromotionRecoveryError(err)
	return !confined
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
		return nil, e.recordStop(ctx, promotion, err)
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
		err = e.restoreDestinationAfterInterruptedStage(ctx, promotion)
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
	if err := e.restoreDestinationAfterInterruptedStage(ctx, promotion); err != nil {
		return err
	}
	source, err := inspectPromotionTree(ctx, promotion.SourcePath)
	if err != nil {
		return fmt.Errorf("plan draft workspace: %w", err)
	}
	if err := e.removePreparedCopy(ctx, promotion); err != nil {
		return err
	}
	manifest, state, recorder, err := recordStagePlan(promotion, source, e.stageHooks)
	if err != nil {
		return err
	}
	if err := workspace.CopyTreeExact(ctx, promotion.SourcePath, promotion.StagePath, manifest.Entries, manifest.RootMode, recorder); err != nil {
		return fmt.Errorf("stage draft workspace: %w", err)
	}
	if promotion.InitGit {
		if err := e.stageGitInit(ctx, promotion, state); err != nil {
			return err
		}
	}
	prepared, err := inspectPromotionTree(ctx, promotion.StagePath)
	if err != nil {
		return fmt.Errorf("verify staged workspace: %w", err)
	}
	if err := prepared.matches(manifest, state, true, promotion.InitGit); err != nil {
		return err
	}
	digest := prepared.digest
	sourceDigest, err := workspace.TreeSHA256(ctx, promotion.SourcePath)
	if err != nil {
		return fmt.Errorf("hash draft workspace: %w", err)
	}
	if sourceDigest != source.digest {
		return fmt.Errorf("draft workspace changed while it was staged")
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
	return wrapPromotionStoreError("advance promotion to staged", err)
}

func (e *PromotionEngine) install(ctx context.Context, promotion *Promotion) error {
	unlock, err := LockAttachmentPaths(ctx, promotion.DestinationPath)
	if err != nil {
		return err
	}
	defer unlock()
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
		stageIdentity, err := fspath.EntryIdentity(promotion.StagePath)
		if err != nil {
			return fmt.Errorf("identify staged workspace: %w", err)
		}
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
		if promotion.DestinationIdentity == "" {
			return fmt.Errorf("chosen folder %s cannot be verified without stored destination identity; its contents were preserved", promotion.DestinationPath)
		}
		destIdentity, err := fspath.EntryIdentity(promotion.DestinationPath)
		if err != nil {
			return fmt.Errorf("identify chosen folder %s: %w", promotion.DestinationPath, err)
		}
		if !fspath.SameEntryAcrossRestart(promotion.DestinationIdentity, destIdentity) {
			return fmt.Errorf("chosen folder %s changed before install; its contents were preserved", promotion.DestinationPath)
		}
		if err := e.files.RenameGuarded(promotion.DestinationPath, promotion.ReservationPath, promotion.DestinationIdentity); err != nil {
			return fmt.Errorf("reserve destination: %w", err)
		}
		if err := e.files.RenameGuarded(promotion.StagePath, promotion.DestinationPath, stageIdentity); err != nil {
			_ = e.files.RenameGuarded(promotion.ReservationPath, promotion.DestinationPath, promotion.DestinationIdentity)
			return fmt.Errorf("install staged workspace: %w", err)
		}
	case stageExists && reservationExists && !destinationExists:
		if err := verifyReservedDestinationIdentity(promotion); err != nil {
			return err
		}
		stageIdentity, err := fspath.EntryIdentity(promotion.StagePath)
		if err != nil {
			return fmt.Errorf("identify staged workspace: %w", err)
		}
		digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
		if err != nil {
			return err
		}
		if digest != promotion.ManifestSHA256 {
			markStageRemovalRefused(promotion, e.stageHooks)
			return fmt.Errorf("staged workspace changed before install")
		}
		if err := e.files.RenameGuarded(promotion.StagePath, promotion.DestinationPath, stageIdentity); err != nil {
			return fmt.Errorf("finish staged workspace install: %w", err)
		}
	case !stageExists && reservationExists && destinationExists:
		// The two renames completed before the durable phase advanced.
		if err := verifyReservedDestinationIdentity(promotion); err != nil {
			return err
		}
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
	clearStageRecord(promotion)
	if err := e.removePromotedDraft(ctx, promotion); err != nil {
		return nil, err
	}
	if gone, err := removeIfEmpty(promotion.ReservationPath); err != nil {
		return nil, fmt.Errorf("%w: remove reservation folder %s: %w", ErrPromotionCleanupFailed, promotion.ReservationPath, err)
	} else if !gone {
		return nil, fmt.Errorf("%w: reservation folder %s is not empty", ErrPromotionCleanupFailed, promotion.ReservationPath)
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
func (e *PromotionEngine) removePromotedDraft(ctx context.Context, promotion *Promotion) error {
	moved := promotedDraftRemovalPath(promotion.SourcePath)
	movedGone, movedErr := removeIfEmpty(moved)
	sourceGone, sourceErr := removeIfEmpty(promotion.SourcePath)
	if err := errors.Join(movedErr, sourceErr); err != nil {
		return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	if movedGone && sourceGone {
		return nil
	}
	if !movedGone {
		gone, err := e.removeUnchangedDraft(ctx, promotion, moved)
		if err != nil || !gone || sourceGone {
			return err
		}
	}
	identity, err := unchangedDraft(ctx, promotion, promotion.SourcePath)
	if err != nil || identity == "" {
		return err
	}
	if err := e.files.MoveDraft(promotion.SourcePath, moved, identity); err != nil {
		if errors.Is(err, fseffect.ErrUnsupported) {
			return nil
		}
		return fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	_, err = e.removeUnchangedDraft(ctx, promotion, moved)
	if err != nil {
		restore := e.files.MoveDraft(moved, promotion.SourcePath, identity)
		return errors.Join(err, restore)
	}
	return nil
}

func (e *PromotionEngine) removeUnchangedDraft(ctx context.Context, promotion *Promotion, path string) (bool, error) {
	dataDir := filepath.Dir(filepath.Dir(promotion.SourcePath))
	folders := bloblifecycle.Folders(dataDir)
	folders.Lock()
	defer folders.Unlock()

	tree, err := inspectPromotionTree(ctx, path)
	if errors.Is(err, errPreparedCopyChanged) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrPromotionCleanupFailed, err)
	}
	if tree.digest != promotion.SourceSHA256 {
		return false, nil
	}
	other := survivingFolder{
		path:            promotion.DestinationPath,
		identity:        promotion.DestinationIdentity,
		ctx:             ctx,
		manifestSHA256:  promotion.ManifestSHA256,
		requireManifest: true,
	}
	if err := e.remove(tree, other, ""); err != nil {
		// A refusal alone leaves the draft in place. A joined restore or
		// rescue error also tells the user where their changes ended up.
		for _, refusal := range []error{fseffect.ErrPostcondition, fseffect.ErrUnsupported} {
			if errorTreeAll(err, nil, func(leaf error) bool { return errors.Is(leaf, refusal) }) {
				return false, nil
			}
		}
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
	cleanDest := filepath.Clean(destination)
	sum := sha256.Sum256([]byte(id + "\x00" + filepath.Base(cleanDest)))
	token := hex.EncodeToString(sum[:16])
	parent := filepath.Dir(cleanDest)
	return filepath.Join(parent, ".paintedwolf-promote-"+token+".stage"),
		filepath.Join(parent, ".paintedwolf-promote-"+token+".reservation")
}

func legacyPromotionPaths(projectID, destination string) (string, string) {
	id := strings.TrimSpace(projectID)
	return destination + ".paintedwolf-promote-" + id + ".stage",
		destination + ".paintedwolf-promote-" + id + ".reservation"
}

func validatePromotionPaths(promotion *Promotion) error {
	if promotion == nil || strings.TrimSpace(promotion.ProjectID) == "" {
		return fmt.Errorf("%w: promotion identity is required", ErrPromotionInvalidPath)
	}
	gotStage := filepath.Clean(promotion.StagePath)
	gotReservation := filepath.Clean(promotion.ReservationPath)
	wantStage, wantReservation := promotionPaths(promotion.ProjectID, promotion.DestinationPath)
	if gotStage == filepath.Clean(wantStage) && gotReservation == filepath.Clean(wantReservation) {
		return nil
	}
	oldStage, oldReservation := legacyPromotionPaths(promotion.ProjectID, promotion.DestinationPath)
	if gotStage == filepath.Clean(oldStage) && gotReservation == filepath.Clean(oldReservation) {
		return nil
	}
	return ErrPromotionInvalidPath
}

func (e *PromotionEngine) restoreDestinationAfterInterruptedStage(ctx context.Context, promotion *Promotion) error {
	unlock, err := LockAttachmentPaths(context.WithoutCancel(ctx), promotion.DestinationPath)
	if err != nil {
		return err
	}
	defer unlock()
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
	if err := verifyReservedDestinationIdentity(promotion); err != nil {
		return err
	}
	if err := e.files.RenameGuarded(promotion.ReservationPath, promotion.DestinationPath, promotion.DestinationIdentity); err != nil {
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
	unlock, err := LockAttachmentPaths(context.WithoutCancel(ctx), promotion.DestinationPath)
	if err != nil {
		return err
	}
	defer unlock()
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
		if err := verifyReservedDestinationIdentity(promotion); err != nil {
			return err
		}
		var destIdentity string
		if destinationExists {
			destIdentity, err = fspath.EntryIdentity(promotion.DestinationPath)
			if err != nil {
				return fmt.Errorf("identify promoted workspace: %w", err)
			}
			if err := e.files.RenameGuarded(promotion.DestinationPath, promotion.StagePath, destIdentity); err != nil {
				return fmt.Errorf("uninstall promoted workspace: %w", err)
			}
			stageExists = true
		}
		if err := e.files.RenameGuarded(promotion.ReservationPath, promotion.DestinationPath, promotion.DestinationIdentity); err != nil {
			if destinationExists {
				return errors.Join(fmt.Errorf("restore chosen folder: %w", err), e.files.RenameGuarded(promotion.StagePath, promotion.DestinationPath, destIdentity))
			}
			return fmt.Errorf("restore chosen folder: %w", err)
		}
	}
	// Only when neither reservation nor prepared copy exists may the saved copy
	// still lie in the chosen folder. In every other state the cancel finishes
	// even if the user deleted or replaced the empty chosen folder.
	if !reservationExists && !stageExists {
		if preparedCopyRemovedForCancel(promotion) {
			return nil
		}
		return requireChosenFolderRestored(promotion)
	}
	if !stageExists {
		return nil
	}
	return e.removePreparedCopy(ctx, promotion)
}

func preparedCopyRemovedForCancel(p *Promotion) bool {
	if !p.CancelRequested {
		return false
	}
	state, err := loadStageState(p)
	return err == nil && state != nil && state.Removal != nil &&
		filepath.Clean(state.StagePath) == filepath.Clean(p.StagePath)
}

// verifyReservedDestinationIdentity confirms that the folder waiting at the
// reservation path is still the original chosen folder recorded before the
// first rename. Without a matching stored identity, recovery refuses rather
// than moving an unrelated folder into the chosen destination.
func verifyReservedDestinationIdentity(promotion *Promotion) error {
	if promotion.DestinationIdentity == "" {
		return fmt.Errorf("reserved folder %s cannot be verified for %s without stored destination identity; both paths were preserved", promotion.ReservationPath, promotion.DestinationPath)
	}
	identity, err := fspath.EntryIdentity(promotion.ReservationPath)
	if err != nil {
		return fmt.Errorf("inspect reserved folder %s for %s: %w", promotion.ReservationPath, promotion.DestinationPath, err)
	}
	if !fspath.SameEntryAcrossRestart(promotion.DestinationIdentity, identity) {
		return fmt.Errorf("reserved folder %s does not match original destination %s; both paths were preserved", promotion.ReservationPath, promotion.DestinationPath)
	}
	return nil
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
