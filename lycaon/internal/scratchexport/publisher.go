package scratchexport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// intentState tracks the durable lifecycle of one publication intent.
type intentState string

const (
	intentStaging intentState = "staging"
	intentReady   intentState = "ready"
)

// PublicationIntent couples a private staged temporary file with its atomic
// no-replace destination rename and origin/custody metadata.
type PublicationIntent struct {
	IntentID       string       `json:"intent_id"`
	SessionID      string       `json:"session_id"`
	InvocationID   string       `json:"invocation_id"`
	DestRel        string       `json:"dest_rel"`
	DisplayPath    string       `json:"display_path"`
	StagedRel      string       `json:"staged_rel"`
	StagedIdentity string       `json:"staged_identity,omitempty"`
	Format         Format       `json:"format"`
	Bytes          int64        `json:"bytes"`
	SHA256         string       `json:"sha256,omitempty"`
	Complete       bool         `json:"complete"`
	Origin         OriginInput  `json:"origin"`
	State          intentState  `json:"state"`
	CreatedAt      string       `json:"created_at"`
}

// PublishRequest describes one scratch export to validate, frame, stage, bind,
// and publish atomically without clobbering any existing destination.
type PublishRequest struct {
	SessionID              string
	InvocationID           string
	ScratchRoot            string
	Destination            string
	ConfiguredSpillCeiling int64
	ProducerLimit          int64
	Origin                 OriginInput
	// Frame receives the effective byte ceiling (after spill ceiling, available
	// quota, and producer limit) and returns the boundary-framed payload.
	Frame func(effectiveCeiling int64) (FramedPayload, error)
}

// Publisher coordinates rooted no-clobber staging, quota accounting, origin
// binding, and crash recovery for session scratch exports.
type Publisher struct {
	Quota      Quota
	Provenance ProvenanceStore
	Outcomes   OutcomeRecorder

	// faultHook is a package-private test hook for simulating crashes between stages.
	faultHook func(stage string) error
}

// Publish validates the destination, reserves scratch quota, frames within the
// effective byte ceiling, stages privately in session scratch, records the
// publication intent and origin/custody metadata before readable publication,
// and installs the file via an atomic no-replace rename.
func (p *Publisher) Publish(ctx context.Context, req PublishRequest) (Receipt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Receipt{}, err
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.InvocationID = strings.TrimSpace(req.InvocationID)
	req.ScratchRoot = strings.TrimSpace(req.ScratchRoot)
	if req.SessionID == "" || req.InvocationID == "" || req.ScratchRoot == "" || req.Frame == nil {
		return Receipt{}, fmt.Errorf("%w: incomplete scratch export request", ErrInvalidDestination)
	}

	// 1. Validate destination lexically and against the live scratch root before
	// any framing or side effects.
	dest, err := PreflightDestination(req.ScratchRoot, req.Destination)
	if err != nil {
		p.recordOutcome(ctx, req, NewExportFailure(req.Destination, err))
		return Receipt{}, err
	}

	// 2. Compute effective byte ceiling = min(configured spill ceiling, available quota, producer limit).
	availQuota := int64(-1)
	if p.Quota != nil {
		availQuota, err = p.Quota.Available(ctx, req.SessionID)
		if err != nil {
			p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
			return Receipt{}, err
		}
	}
	ceiling := EffectiveCeiling(req.ConfiguredSpillCeiling, availQuota, req.ProducerLimit)
	if ceiling <= 0 {
		err = fmt.Errorf("%w: effective export ceiling is 0 bytes", ErrQuotaExceeded)
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}

	// 3. Frame the export payload within the effective byte ceiling.
	framed, err := req.Frame(ceiling)
	if err != nil {
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}
	if !framed.Format.Valid() {
		err = fmt.Errorf("%w: %q", ErrInvalidFormat, framed.Format)
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}
	payloadBytes := int64(len(framed.Bytes))
	if payloadBytes > ceiling {
		err = fmt.Errorf("%w: framed payload (%d bytes) exceeds ceiling (%d bytes)", ErrQuotaExceeded, payloadBytes, ceiling)
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}

	// 4. Reserve scratch quota for the staged/published bytes.
	commitQuota := func(int64) {}
	releaseQuota := func() {}
	if p.Quota != nil {
		commitQuota, releaseQuota, err = p.Quota.Reserve(ctx, req.SessionID, payloadBytes)
		if err != nil {
			p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
			return Receipt{}, err
		}
	}
	committed := false
	defer func() {
		if !committed {
			releaseQuota()
		}
	}()

	if err := ctx.Err(); err != nil {
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}

	// 5. Record publication intent in "staging" state before writing the temp file.
	intentID := uuid.NewString()
	stagedRel := stageSubdir + "/" + intentID + ".tmp"
	intentRel := intentsSubdir + "/" + intentID + ".json"
	origin := NormalizeOrigin(req.Origin)

	intent := PublicationIntent{
		IntentID:     intentID,
		SessionID:    req.SessionID,
		InvocationID: req.InvocationID,
		DestRel:      dest.RelPath,
		DisplayPath:  dest.DisplayPath,
		StagedRel:    stagedRel,
		Format:       framed.Format,
		Bytes:        payloadBytes,
		Complete:     framed.Complete,
		Origin:       origin,
		State:        intentStaging,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := writeIntent(req.ScratchRoot, intentRel, intent); err != nil {
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}

	// 6. Stage privately inside session scratch.
	stagedResult, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: req.ScratchRoot, Rel: filepath.FromSlash(stagedRel)},
		Source:   bytes.NewReader(framed.Bytes),
		Mode:     0o600,
		DirMode:  0o700,
	})
	if err != nil {
		cleanupStaging(req.ScratchRoot, stagedRel, intentRel, "")
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}
	if err := p.injectFault("after_stage"); err != nil {
		// Simulate crash before cleanup/ready transition: leave intent + temp for recovery.
		return Receipt{}, err
	}
	if err := ctx.Err(); err != nil {
		cleanupStaging(req.ScratchRoot, stagedRel, intentRel, "")
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}

	stagedIdentity, err := verifyStagedRegularFile(req.ScratchRoot, stagedRel, stagedResult.Bytes)
	if err != nil {
		cleanupStaging(req.ScratchRoot, stagedRel, intentRel, "")
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}

	// 7. Record "ready" publication intent (coupling staged identity, digest, and
	// origin/custody metadata) BEFORE making the file readable at destination.
	intent.StagedIdentity = stagedIdentity
	intent.Bytes = stagedResult.Bytes
	intent.SHA256 = stagedResult.SHA256
	intent.State = intentReady
	if err := writeIntent(req.ScratchRoot, intentRel, intent); err != nil {
		cleanupStaging(req.ScratchRoot, stagedRel, intentRel, stagedIdentity)
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}
	if err := p.injectFault("after_ready_intent"); err != nil {
		// Simulate crash after ready intent before rename: recovery can complete or clean up.
		return Receipt{}, err
	}

	// 8. Atomic no-replace rename into existing parent directory.
	renameErr := fseffect.RelocateGuardedExistingParent(
		fseffect.Location{Root: req.ScratchRoot, Rel: filepath.FromSlash(stagedRel)},
		fseffect.Location{Root: req.ScratchRoot, Rel: filepath.FromSlash(dest.RelPath)},
		stagedIdentity,
	)
	if renameErr != nil {
		cleanupStaging(req.ScratchRoot, stagedRel, intentRel, stagedIdentity)
		mapped := mapPublishError(req.ScratchRoot, dest, renameErr)
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, mapped))
		return Receipt{}, mapped
	}
	if err := p.injectFault("after_rename"); err != nil {
		// Simulate crash after rename before provenance/intent settlement.
		return Receipt{}, err
	}

	// 9. Verify published file version and bind final provenance before clearing intent.
	version, err := verifyPublishedRegularFile(req.ScratchRoot, dest.RelPath, stagedResult.Bytes, stagedIdentity)
	if err != nil {
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}
	originRec := buildOriginRecord(intent, version)
	if err := p.Provenance.Record(req.ScratchRoot, originRec); err != nil {
		p.recordOutcome(ctx, req, NewExportFailure(dest.DisplayPath, err))
		return Receipt{}, err
	}
	_ = removeFile(req.ScratchRoot, intentRel)

	commitQuota(stagedResult.Bytes)
	committed = true

	receipt := Receipt{
		SavedPath:         dest.DisplayPath,
		RelPath:           dest.RelPath,
		Format:            framed.Format,
		Bytes:             stagedResult.Bytes,
		SHA256:            stagedResult.SHA256,
		Complete:          framed.Complete,
		Lines:             framed.Lines,
		Rows:              framed.Rows,
		OriginalTotal:     framed.OriginalTotal,
		ProducerTruncated: framed.ProducerTruncated,
		ExportTruncated:   framed.ExportTruncated,
		Continuation:      framed.Continuation,
		FileVersion:       version,
	}
	p.recordOutcome(ctx, req, NewExportSuccess(receipt))
	return receipt, nil
}

func (p *Publisher) recordOutcome(ctx context.Context, req PublishRequest, outcome ExportOutcome) {
	if p == nil || p.Outcomes == nil {
		return
	}
	_ = p.Outcomes.RecordExportOutcome(ctx, req.SessionID, req.InvocationID, outcome)
}

func (p *Publisher) injectFault(stage string) error {
	if p == nil || p.faultHook == nil {
		return nil
	}
	return p.faultHook(stage)
}

func writeIntent(scratchRoot, intentRel string, intent PublicationIntent) error {
	data, err := json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("marshal publication intent: %w", err)
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(intentRel)},
		Source:   bytes.NewReader(data),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

func verifyStagedRegularFile(scratchRoot, stagedRel string, expectedBytes int64) (string, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(stagedRel, false, nil)
	if err != nil {
		return "", err
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return "", fmt.Errorf("%w: staged file verification failed", ErrProvenanceMismatch)
	}
	return fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(stagedRel)))
}

func verifyPublishedRegularFile(scratchRoot, destRel string, expectedBytes int64, expectedIdentity string) (FileVersion, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return FileVersion{}, err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(destRel, false, nil)
	if err != nil {
		return FileVersion{}, err
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return FileVersion{}, fmt.Errorf("%w: published file verification failed", ErrProvenanceMismatch)
	}
	f, err := root.Open(destRel)
	if err != nil {
		return FileVersion{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return FileVersion{}, err
	}
	version, err := captureFileVersion(filepath.Join(scratchRoot, filepath.FromSlash(destRel)), info)
	if err != nil {
		return FileVersion{}, err
	}
	if expectedIdentity != "" && !fspath.SameEntryAcrossRestart(expectedIdentity, version.EntryIdentity) {
		return FileVersion{}, fmt.Errorf("%w: published entry identity differs from staged file", ErrProvenanceMismatch)
	}
	return version, nil
}

func buildOriginRecord(intent PublicationIntent, version FileVersion) OriginRecord {
	origin := NormalizeOrigin(intent.Origin)
	return OriginRecord{
		SessionID:         intent.SessionID,
		InvocationID:      intent.InvocationID,
		RelPath:           intent.DestRel,
		DisplayPath:       intent.DisplayPath,
		Format:            intent.Format,
		SHA256:            intent.SHA256,
		Bytes:             intent.Bytes,
		FileVersion:       version,
		Custody:           origin.Custody,
		ExternalUntrusted: origin.ExternalUntrusted,
		SourceHandle:      origin.SourceHandle,
		SourceTool:        origin.SourceTool,
		SourceURLs:        origin.SourceURLs,
		ExactMappingValid: origin.ExactMappingValid,
		Ranges:            origin.Ranges,
		PublishedAt:       time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func mapPublishError(scratchRoot string, dest Destination, err error) error {
	if errors.Is(err, fseffect.ErrSymlink) {
		return fmt.Errorf("%w: %s", ErrSymlinkComponent, dest.RelPath)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrParentMissing, dest.ParentRel)
	}
	if errors.Is(err, fs.ErrExist) {
		// Re-inspect occupant to preserve specific target classification.
		if _, preflightErr := PreflightDestination(scratchRoot, dest.RelPath); preflightErr != nil {
			return preflightErr
		}
		return fmt.Errorf("%w: %s", ErrDestinationExists, dest.RelPath)
	}
	return err
}

func cleanupStaging(scratchRoot, stagedRel, intentRel, expectedIdentity string) {
	if stagedRel != "" {
		_ = removeStagedFile(scratchRoot, stagedRel, expectedIdentity)
	}
	if intentRel != "" {
		_ = removeFile(scratchRoot, intentRel)
	}
}

func removeStagedFile(scratchRoot, stagedRel, expectedIdentity string) error {
	if !strings.HasPrefix(stagedRel, stageSubdir+"/") {
		return ErrReservedPath
	}
	return fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(stagedRel)},
		BeforeCommit: func(target fseffect.Target) error {
			if expectedIdentity == "" {
				return nil
			}
			actual, err := fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(stagedRel)))
			if err != nil {
				return err
			}
			if !fspath.SameEntryAcrossRestart(expectedIdentity, actual) {
				return ErrProvenanceMismatch
			}
			return nil
		},
	})
}

func removeFile(scratchRoot, rel string) error {
	err := fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(rel)},
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
