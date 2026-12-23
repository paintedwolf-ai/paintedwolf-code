package scratchexport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratch"
)

// Publisher saves one framed result as a new file in a session's scratch folder.
type Publisher struct {
	Quota      *SessionQuota
	Provenance ProvenanceStore
	Outcomes   OutcomeRecorder

	// reached is a package-private test hook called as an export passes a stage.
	reached func(stage string)
	// stageReplace is a package-private test seam overriding fseffect.Replace during staging.
	stageReplace func(fseffect.ReplaceRequest) (fseffect.Result, error)
	// relocateDest is a package-private test seam overriding fseffect.RelocateGuardedExistingParent.
	relocateDest func(from, to fseffect.Location, expected string) error
}

func (p *Publisher) reach(stage string) {
	if p.reached != nil {
		p.reached(stage)
	}
}

// exportFolders locates the scratch folder a file is saved to and the private
// folder its records live in.
type exportFolders struct {
	scratch string
	meta    string
}

func newExportFolders(scratchRoot, metaRoot string) (exportFolders, error) {
	at := exportFolders{scratch: strings.TrimSpace(scratchRoot), meta: strings.TrimSpace(metaRoot)}
	if at.scratch == "" {
		return at, ErrScratchUnavailable
	}
	return at, validateHostMetaRoot(at.meta, at.scratch)
}

// Publish saves the framed result once per invocation. A repeated invocation
// returns what the first one did. An error means no file was saved.
func (p *Publisher) Publish(ctx context.Context, req ServiceRequest) (Receipt, error) {
	at, intent, err := beginExport(req)
	if err != nil {
		return Receipt{}, err
	}
	if req.Frame == nil {
		return Receipt{}, fmt.Errorf("%w: export has no content", ErrInvalidFormat)
	}
	unlock, err := lockFolder(ctx, at.scratch)
	if err != nil {
		return Receipt{}, err
	}
	defer unlock()

	outcome, settled, err := p.settleRecorded(ctx, at, intent.SessionID, intent.InvocationID, req.AuthorizeWrite)
	if err != nil && !settled {
		return Receipt{}, err
	}
	if settled {
		return outcome.receipt()
	}
	if err := p.stage(ctx, at, req, &intent); err != nil {
		return Receipt{}, p.fail(ctx, at, intent, err, req.FallbackResponse)
	}
	if err := p.makeVisible(ctx, at, intent, req.AuthorizeWrite); err != nil {
		return Receipt{}, p.fail(ctx, at, intent, err, req.FallbackResponse)
	}
	p.reach("after_rename")
	outcome, err = p.settleVisible(ctx, at, intent)
	if err != nil && !outcome.Succeeded {
		intent.Renamed = leftStaging(at, intent)
		return Receipt{}, p.fail(ctx, at, intent, err, req.FallbackResponse)
	}
	return outcome.receipt()
}

func beginExport(req ServiceRequest) (exportFolders, PublicationIntent, error) {
	intent := PublicationIntent{
		SessionID:    strings.TrimSpace(req.SessionID),
		InvocationID: strings.TrimSpace(req.InvocationID),
		SurfaceID:    strings.TrimSpace(req.SurfaceID),
		DestRel:      strings.TrimSpace(req.Destination),
		DisplayPath:  SafeScratchDestDisplay(req.Destination),
		Origin:       req.Origin,
		State:        intentStaging,
	}
	at, err := newExportFolders(req.ScratchRoot, req.HostMetaRoot)
	if err == nil && (intent.SessionID == "" || intent.InvocationID == "") {
		err = fmt.Errorf("%w: session and invocation identity are required", ErrInvalidDestination)
	}
	return at, intent, err
}

// stage frames the result into the room that is left and leaves it as a
// verified private file with a ready intent. Nothing is visible yet.
func (p *Publisher) stage(ctx context.Context, at exportFolders, req ServiceRequest, intent *PublicationIntent) error {
	dest, err := admitDestination(ctx, at.scratch, intent.DestRel, req.AuthorizeWrite)
	if err != nil {
		return err
	}
	intent.DestRel, intent.DisplayPath = dest.RelPath, dest.DisplayPath
	framed, err := p.frame(ctx, at.scratch, req)
	if err != nil {
		return err
	}
	intent.describe(framed)
	if err := ctx.Err(); err != nil {
		return err
	}
	// The intent names the staged file before that file exists.
	if err := intent.write(at.meta); err != nil {
		return err
	}
	replace := p.stageReplace
	if replace == nil {
		replace = fseffect.Replace
	}
	if _, err := replace(fseffect.ReplaceRequest{
		Location:  fseffect.Location{Root: at.scratch, Rel: filepath.FromSlash(intent.stagedRel())},
		Source:    bytes.NewReader(framed.Bytes),
		Mode:      0o600,
		DirMode:   0o700,
		NoReplace: true,
	}); err != nil {
		return err
	}
	p.reach("after_stage_replace")
	intent.StagedIdentity, err = verifyStagedRegularFile(at.scratch, intent.stagedRel(), intent.Bytes)
	if err != nil {
		return err
	}
	if err := intent.write(at.meta); err != nil {
		return err
	}
	p.reach("after_stage")
	if req.FormatResponse != nil {
		intent.ResponseBody, err = req.FormatResponse(buildReceipt(*intent))
		if err != nil {
			return fmt.Errorf("format export response: %w", err)
		}
	}
	ready := *intent
	ready.State = intentReady
	if err := ready.write(at.meta); err != nil {
		return err
	}
	*intent = ready
	p.reach("after_ready_intent")
	return nil
}

// frame asks the producer for as much as fits in the room that is left.
func (p *Publisher) frame(ctx context.Context, scratchRoot string, req ServiceRequest) (FramedPayload, error) {
	room, err := p.Quota.Available(ctx, scratchRoot)
	if err != nil {
		return FramedPayload{}, err
	}
	ceiling := EffectiveCeiling(req.ConfiguredSpillCeiling, room, req.ProducerLimit)
	tooLarge := ErrRecordTooLarge
	if ceiling < EffectiveCeiling(req.ConfiguredSpillCeiling, -1, req.ProducerLimit) {
		tooLarge = ErrQuotaExceeded
	}
	if ceiling <= 0 {
		return FramedPayload{}, fmt.Errorf("%w: no room is left", tooLarge)
	}
	framed, err := req.Frame(ceiling)
	if errors.Is(err, ErrRecordTooLarge) {
		return FramedPayload{}, fmt.Errorf("%w: %w", tooLarge, err)
	}
	if err != nil {
		return FramedPayload{}, err
	}
	if !framed.Format.Valid() {
		return FramedPayload{}, fmt.Errorf("%w: %q", ErrInvalidFormat, framed.Format)
	}
	if size := int64(len(framed.Bytes)); size > ceiling {
		return FramedPayload{}, fmt.Errorf("%w: %d bytes do not fit in %d", tooLarge, size, ceiling)
	}
	return framed, nil
}

func (i *PublicationIntent) describe(framed FramedPayload) {
	sum := sha256.Sum256(framed.Bytes)
	i.Format = framed.Format
	i.Bytes = int64(len(framed.Bytes))
	i.SHA256 = hex.EncodeToString(sum[:])
	i.Complete = framed.Complete
	i.Lines, i.Rows, i.OriginalTotal = framed.Lines, framed.Rows, framed.OriginalTotal
	i.ProducerTruncated, i.ExportTruncated = framed.ProducerTruncated, framed.ExportTruncated
	i.Continuation = framed.Continuation
	i.Origin = NormalizeOrigin(i.Origin)
}

// makeVisible is the one place an export becomes a file the session can see,
// for a live call and for one finished after a restart: it asks for permission
// and then renames. A nil error means the file is visible.
func (p *Publisher) makeVisible(ctx context.Context, at exportFolders, intent PublicationIntent, authorize WriteAuthorizer) error {
	dest, err := admitDestination(ctx, at.scratch, intent.DestRel, authorize)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	relocate := p.relocateDest
	if relocate == nil {
		relocate = fseffect.RelocateGuardedExistingParent
	}
	err = relocate(
		fseffect.Location{Root: at.scratch, Rel: filepath.FromSlash(intent.stagedRel())},
		fseffect.Location{Root: at.scratch, Rel: filepath.FromSlash(dest.RelPath)},
		intent.StagedIdentity,
	)
	if err == nil {
		return nil
	}
	// A rename can succeed and still report that the folder was not flushed.
	if matches, _ := verifyFileMatchesIntent(at.scratch, dest.RelPath, intent); matches {
		warnExport(ctx, intent, "flush the folder of a saved result", err)
		return nil
	}
	return mapPublishError(at.scratch, dest, err)
}

// admitDestination asks whether the session may write destRel now and whether
// a new file can be made there.
func admitDestination(ctx context.Context, scratchRoot, destRel string, authorize WriteAuthorizer) (scratch.Destination, error) {
	dest, err := authorizeDestination(ctx, destRel, authorize)
	if err != nil {
		return scratch.Destination{}, err
	}
	return PreflightDestination(scratchRoot, dest.RelPath)
}

func authorizeDestination(ctx context.Context, destRel string, authorize WriteAuthorizer) (scratch.Destination, error) {
	dest, err := scratch.NormalizeDestination(destRel)
	if err != nil {
		return scratch.Destination{}, err
	}
	if authorize == nil {
		return scratch.Destination{}, fmt.Errorf("%w: scratch write authorizer is required", ErrWriteNotAuthorized)
	}
	err = authorize(ctx, dest)
	var settled refusal
	switch {
	case err == nil:
		return dest, nil
	case ctx.Err() != nil:
		// A stopped check has not been answered; it is no denial.
		return scratch.Destination{}, ctx.Err()
	case errors.As(err, &settled):
		return scratch.Destination{}, settled.cause
	case errors.Is(err, ErrWriteNotAuthorized):
		return scratch.Destination{}, err
	default:
		slog.WarnContext(ctx, "scratch export: read whether the session may write", "error", err)
		return scratch.Destination{}, fmt.Errorf("%w: %w", ErrAuthorityUnavailable, err)
	}
}

// refusal answers the permission check of an export that its caller has given
// up, for the reason it was given up.
type refusal struct{ cause error }

func (r refusal) Error() string { return r.cause.Error() }
