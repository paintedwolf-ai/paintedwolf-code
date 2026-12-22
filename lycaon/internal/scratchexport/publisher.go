package scratchexport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
)

// intentState tracks the durable lifecycle of one host-owned publication intent.
type intentState string

const (
	intentStaging   intentState = "staging"
	intentReady     intentState = "ready"
	intentPublished intentState = "published"
	intentFailed    intentState = "failed"
)

// PublicationIntent couples a private staged temporary file in session scratch
// with its atomic no-replace destination rename, host-authoritative custody
// metadata, quota settlement, and outcome persistence.
type PublicationIntent struct {
	IntentID          string                   `json:"intent_id"`
	SessionID         string                   `json:"session_id"`
	InvocationID      string                   `json:"invocation_id"`
	DestRel           string                   `json:"dest_rel"`
	DisplayPath       string                   `json:"display_path"`
	StagedRel         string                   `json:"staged_rel"`
	StagedIdentity    string                   `json:"staged_identity,omitempty"`
	StagedStat        *scratch.StatFingerprint `json:"staged_stat,omitempty"`
	Format            Format                   `json:"format"`
	Bytes             int64                    `json:"bytes"`
	SHA256            string                   `json:"sha256,omitempty"`
	Complete          bool                     `json:"complete"`
	Lines             *int64                   `json:"lines,omitempty"`
	Rows              *int64                   `json:"rows,omitempty"`
	OriginalTotal     *int64                   `json:"original_total,omitempty"`
	ProducerTruncated bool                     `json:"producer_truncated,omitempty"`
	ExportTruncated   bool                     `json:"export_truncated,omitempty"`
	Continuation      any                      `json:"continuation,omitempty"`
	Origin            OriginInput              `json:"origin"`
	State             intentState              `json:"state"`
	PostRename        bool                     `json:"post_rename,omitempty"`
	QuotaSettled      bool                     `json:"quota_settled,omitempty"`
	StagedCleanupDone bool                     `json:"staged_cleanup_done,omitempty"`
	Receipt           *Receipt                 `json:"receipt,omitempty"`
	ResponseBody      string                   `json:"response_body,omitempty"`
	FailureCode       string                   `json:"failure_code,omitempty"`
	FailureDetail     string                   `json:"failure_detail,omitempty"`
	CreatedAt         string                   `json:"created_at"`
}

// PublishRequest describes one scratch export to validate, frame, stage, bind,
// and publish atomically without clobbering any existing destination.
type PublishRequest struct {
	SessionID    string
	InvocationID string
	ScratchRoot  string
	// HostMetaRoot is the host-owned metadata directory outside writable
	// ScratchRoot where publication intents and provenance records live.
	HostMetaRoot           string
	Destination            string
	ConfiguredSpillCeiling int64
	ProducerLimit          int64
	Origin                 OriginInput
	// Frame receives the effective byte ceiling (after spill ceiling, available
	// quota, and producer limit) and returns the boundary-framed payload.
	Frame func(effectiveCeiling int64) (FramedPayload, error)
	// FormatResponse optionally renders the bounded saved envelope for receipt
	// so durable intent and RecordExportOutcome persist it atomically in one write.
	FormatResponse func(receipt Receipt) (string, error)
	// FallbackResponse optionally renders the bounded post-consumption fallback
	// response on export failure so durable intent and RecordExportOutcome retain
	// it atomically without turning a completed operation into a fresh rejection.
	FallbackResponse func(exportErr error) string
}

// Publisher coordinates rooted no-clobber staging, quota accounting, origin
// binding, outcome persistence, and crash recovery for session scratch exports.
type Publisher struct {
	Quota      Quota
	Provenance ProvenanceStore
	Outcomes   OutcomeRecorder

	// faultHook is a package-private test hook for simulating crashes between stages.
	faultHook func(stage string) error
	// stageReplace is a package-private test seam overriding fseffect.Replace during staging.
	stageReplace func(fseffect.ReplaceRequest) (fseffect.Result, error)
	// relocateDest is a package-private test seam overriding fseffect.RelocateGuardedExistingParent.
	relocateDest func(from, to fseffect.Location, expected string) error
}

func (p *Publisher) relocateDestination(from, to fseffect.Location, expected string) error {
	if p != nil && p.relocateDest != nil {
		return p.relocateDest(from, to, expected)
	}
	return fseffect.RelocateGuardedExistingParent(from, to, expected)
}

// sessionLocks coordinate live publishers (RLock) against Recover (Lock) per
// (hostMetaRoot, sessionID), while occurrenceLocks serialize overlapping
// Publish/replay calls for the exact same (hostMetaRoot, sessionID, invocationID).
var (
	sessionLocksMu    sync.Mutex
	sessionLocks      = map[string]*sessionRefLock{}
	occurrenceLocksMu sync.Mutex
	occurrenceLocks   = map[string]*occurrenceRefLock{}
)

type sessionRefLock struct {
	mu   sync.RWMutex
	refs int
}

type occurrenceRefLock struct {
	mu   sync.Mutex
	refs int
}

func lockSessionExclusive(hostMetaRoot, sessionID string) func() {
	key := filepath.Clean(hostMetaRoot) + "\x00" + strings.TrimSpace(sessionID)
	sessionLocksMu.Lock()
	l := sessionLocks[key]
	if l == nil {
		l = &sessionRefLock{}
		sessionLocks[key] = l
	}
	l.refs++
	sessionLocksMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		sessionLocksMu.Lock()
		l.refs--
		if l.refs == 0 && sessionLocks[key] == l {
			delete(sessionLocks, key)
		}
		sessionLocksMu.Unlock()
	}
}

func lockSessionShared(hostMetaRoot, sessionID string) func() {
	key := filepath.Clean(hostMetaRoot) + "\x00" + strings.TrimSpace(sessionID)
	sessionLocksMu.Lock()
	l := sessionLocks[key]
	if l == nil {
		l = &sessionRefLock{}
		sessionLocks[key] = l
	}
	l.refs++
	sessionLocksMu.Unlock()

	l.mu.RLock()
	return func() {
		l.mu.RUnlock()
		sessionLocksMu.Lock()
		l.refs--
		if l.refs == 0 && sessionLocks[key] == l {
			delete(sessionLocks, key)
		}
		sessionLocksMu.Unlock()
	}
}

func lockOccurrence(hostMetaRoot, sessionID, invocationID string) func() {
	key := filepath.Clean(hostMetaRoot) + "\x00" + strings.TrimSpace(sessionID) + "\x00" + strings.TrimSpace(invocationID)
	occurrenceLocksMu.Lock()
	l := occurrenceLocks[key]
	if l == nil {
		l = &occurrenceRefLock{}
		occurrenceLocks[key] = l
	}
	l.refs++
	occurrenceLocksMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		occurrenceLocksMu.Lock()
		l.refs--
		if l.refs == 0 && occurrenceLocks[key] == l {
			delete(occurrenceLocks, key)
		}
		occurrenceLocksMu.Unlock()
	}
}

func (p *Publisher) framePublishPayload(ctx context.Context, req PublishRequest) (FramedPayload, int64, error) {
	availQuota := int64(-1)
	if p.Quota != nil {
		var err error
		availQuota, err = p.Quota.Available(ctx, req.SessionID)
		if err != nil {
			return FramedPayload{}, 0, err
		}
	}
	ceiling := EffectiveCeiling(req.ConfiguredSpillCeiling, availQuota, req.ProducerLimit)
	if ceiling <= 0 {
		return FramedPayload{}, 0, fmt.Errorf("%w: effective export ceiling is 0 bytes", ErrQuotaExceeded)
	}
	framed, err := req.Frame(ceiling)
	if err != nil {
		return FramedPayload{}, 0, err
	}
	if !framed.Format.Valid() {
		return FramedPayload{}, 0, fmt.Errorf("%w: %q", ErrInvalidFormat, framed.Format)
	}
	payloadBytes := int64(len(framed.Bytes))
	if payloadBytes > ceiling {
		return FramedPayload{}, 0, fmt.Errorf("%w: framed payload (%d bytes) exceeds ceiling (%d bytes)", ErrQuotaExceeded, payloadBytes, ceiling)
	}
	return framed, payloadBytes, nil
}

// stageAndPrepareReadyIntent writes the initial host-owned staging intent,
// atomically stages the payload privately in session scratch, binds verified
// file identity, renders any bounded response body, and transitions the intent
// to ready. It returns retainedQuota=true whenever staged bytes remain on disk
// under a conservative quota hold that must not be released by Publish's defer.
func (p *Publisher) stageAndPrepareReadyIntent(
	ctx context.Context,
	req PublishRequest,
	dest Destination,
	framed FramedPayload,
	payloadBytes int64,
) (string, PublicationIntent, bool, error) {
	// 5. Record host-owned "staging" reservation intent BEFORE writing any
	// bytes to session scratch so even a crash between Replace and identity
	// verification is durably tracked with exact expected path, size, and SHA-256.
	intentID := uuid.NewString()
	stagedRel, err := expectedStagedRel(intentID)
	if err != nil {
		_, failErr := p.failBeforeStaging(ctx, req, dest.DisplayPath, err)
		return "", PublicationIntent{}, false, failErr
	}
	intentRel := intentsSubdir + "/" + intentID + ".json"
	originInput := req.Origin
	if framed.Origin != nil {
		originInput = *framed.Origin
	}
	origin := NormalizeOrigin(originInput)
	sum := sha256.Sum256(framed.Bytes)
	payloadSHA := hex.EncodeToString(sum[:])

	intent := PublicationIntent{
		IntentID:          intentID,
		SessionID:         req.SessionID,
		InvocationID:      req.InvocationID,
		DestRel:           dest.RelPath,
		DisplayPath:       dest.DisplayPath,
		StagedRel:         stagedRel,
		Format:            framed.Format,
		Bytes:             payloadBytes,
		SHA256:            payloadSHA,
		Complete:          framed.Complete,
		Lines:             framed.Lines,
		Rows:              framed.Rows,
		OriginalTotal:     framed.OriginalTotal,
		ProducerTruncated: framed.ProducerTruncated,
		ExportTruncated:   framed.ExportTruncated,
		Continuation:      framed.Continuation,
		Origin:            origin,
		State:             intentStaging,
		CreatedAt:         time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := writeIntent(req.HostMetaRoot, intentRel, intent); err != nil {
		_, failErr := p.failBeforeStaging(ctx, req, dest.DisplayPath, err)
		return "", PublicationIntent{}, false, failErr
	}

	// 6. Stage privately inside session scratch with atomic no-replace creation.
	replaceFn := p.stageReplace
	if replaceFn == nil {
		replaceFn = fseffect.Replace
	}
	stagedResult, err := replaceFn(fseffect.ReplaceRequest{
		Location:  fseffect.Location{Root: req.ScratchRoot, Rel: filepath.FromSlash(stagedRel)},
		Source:    bytes.NewReader(framed.Bytes),
		Mode:      0o600,
		DirMode:   0o700,
		NoReplace: true,
	})
	if err != nil {
		retained, failErr := p.failWithIntent(ctx, req, intentRel, intent, err)
		return "", PublicationIntent{}, retained, failErr
	}
	if err := p.injectFault("after_stage_replace"); err != nil {
		// Crash simulation between staging Replace and verified identity binding:
		// keep the conservative quota hold active because staged bytes are on disk.
		return "", PublicationIntent{}, true, err
	}
	stagedIdentity, stagedStat, err := verifyStagedRegularFile(req.ScratchRoot, stagedRel, stagedResult.Bytes)
	if err != nil {
		retained, failErr := p.failWithIntent(ctx, req, intentRel, intent, err)
		return "", PublicationIntent{}, retained, failErr
	}
	intent.StagedIdentity = stagedIdentity
	intent.StagedStat = stagedStat
	intent.Bytes = stagedResult.Bytes
	intent.SHA256 = stagedResult.SHA256
	if err := writeIntent(req.HostMetaRoot, intentRel, intent); err != nil {
		retained, failErr := p.failWithIntent(ctx, req, intentRel, intent, err)
		return "", PublicationIntent{}, retained, failErr
	}
	if err := p.injectFault("after_stage"); err != nil {
		// Crash simulation: leave intentStaging + exact StagedIdentity and keep
		// the conservative quota hold active while staged bytes remain on disk.
		return "", PublicationIntent{}, true, err
	}
	if err := ctx.Err(); err != nil {
		retained, failErr := p.failWithIntent(ctx, req, intentRel, intent, err)
		return "", PublicationIntent{}, retained, failErr
	}

	// 7. Render the bounded ResponseBody BEFORE rename and transition host-owned
	// intent to "ready" (binding exact StagedIdentity, Bytes, SHA256,
	// ResponseBody, and Origin/Custody) so both first visibility AND recovery
	// after an interrupted rename preserve continuation and response fidelity.
	if req.FormatResponse != nil {
		previewReceipt := buildReceipt(intent, FileVersion{})
		body, fmtErr := req.FormatResponse(previewReceipt)
		if fmtErr != nil {
			retained, failErr := p.failWithIntent(ctx, req, intentRel, intent, fmt.Errorf("format export response: %w", fmtErr))
			return "", PublicationIntent{}, retained, failErr
		}
		intent.ResponseBody = body
	}
	intent.State = intentReady
	if err := writeIntent(req.HostMetaRoot, intentRel, intent); err != nil {
		retained, failErr := p.failWithIntent(ctx, req, intentRel, intent, err)
		return "", PublicationIntent{}, retained, failErr
	}
	if err := p.injectFault("after_ready_intent"); err != nil {
		// Crash simulation: leave intentReady before rename and keep quota hold.
		return "", PublicationIntent{}, true, err
	}
	return intentRel, intent, false, nil
}

// Publish checks same-occurrence replay, validates the destination, frames the
// payload within the effective byte ceiling and available quota, reserves
// scratch quota, stages privately in session scratch, records host-owned
// publication intent and custody metadata before readable publication, installs
// the file via atomic no-replace rename, settles quota once, and preserves the
// durable intent until outcome recording succeeds.
func (p *Publisher) Publish(ctx context.Context, req PublishRequest) (Receipt, error) {
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.InvocationID = strings.TrimSpace(req.InvocationID)
	req.ScratchRoot = strings.TrimSpace(req.ScratchRoot)
	req.HostMetaRoot = strings.TrimSpace(req.HostMetaRoot)
	if req.SessionID == "" || req.InvocationID == "" || req.ScratchRoot == "" || req.Frame == nil {
		return Receipt{}, fmt.Errorf("%w: incomplete scratch export request", ErrInvalidDestination)
	}
	if err := validateHostMetaRoot(req.HostMetaRoot, req.ScratchRoot); err != nil {
		return Receipt{}, err
	}

	// Hold shared session lock (excluding Recover from acting on live staged
	// temps) and exclusive occurrence lock (serializing overlapping calls for
	// the same occurrence BEFORE rechecking state or invoking Frame).
	unlockSession := lockSessionShared(req.HostMetaRoot, req.SessionID)
	defer unlockSession()
	unlockOcc := lockOccurrence(req.HostMetaRoot, req.SessionID, req.InvocationID)
	defer unlockOcc()

	// 0. Check same-occurrence replay before running any producer or touching files.
	if receipt, replayed, err := p.replayRecordedOccurrenceLocked(ctx, req); replayed {
		return receipt, err
	}

	if err := ctx.Err(); err != nil {
		return p.failBeforeStaging(ctx, req, req.Destination, err)
	}

	// 1. Validate destination lexically and against the live scratch root before
	// invoking any consuming/effectful producer.
	dest, err := PreflightDestination(req.ScratchRoot, req.Destination)
	if err != nil {
		return p.failBeforeStaging(ctx, req, req.Destination, err)
	}

	// 2-3. Compute effective byte ceiling and frame the export payload within it.
	framed, payloadBytes, err := p.framePublishPayload(ctx, req)
	if err != nil {
		return p.failBeforeStaging(ctx, req, dest.DisplayPath, err)
	}

	// 4. Reserve scratch quota keyed by this invocation occurrence.
	releaseQuota := func() {}
	if p.Quota != nil {
		releaseQuota, err = p.Quota.Reserve(ctx, req.SessionID, req.InvocationID, payloadBytes)
		if err != nil {
			return p.failBeforeStaging(ctx, req, dest.DisplayPath, err)
		}
	}
	settledQuota := false
	defer func() {
		if !settledQuota {
			releaseQuota()
		}
	}()

	if err := ctx.Err(); err != nil {
		return p.failBeforeStaging(ctx, req, dest.DisplayPath, err)
	}

	intentRel, intent, retainedQuota, err := p.stageAndPrepareReadyIntent(ctx, req, dest, framed, payloadBytes)
	if err != nil {
		if retainedQuota {
			settledQuota = true
		}
		return Receipt{}, err
	}

	// 8. Atomic no-replace rename into existing parent directory.
	renameErr := p.relocateDestination(
		fseffect.Location{Root: req.ScratchRoot, Rel: filepath.FromSlash(intent.StagedRel)},
		fseffect.Location{Root: req.ScratchRoot, Rel: filepath.FromSlash(dest.RelPath)},
		intent.StagedIdentity,
	)
	if renameErr != nil {
		mapped := mapPublishError(req.ScratchRoot, dest, renameErr)
		// Unix relocation can return a sync error AFTER rename already made the
		// exact staged file visible at dest.RelPath. Preserve PostRename custody
		// and quota accounting whenever our proved file is visible at destination.
		if matches, _ := verifyFileMatchesIntent(req.ScratchRoot, dest.RelPath, intent.StagedIdentity, intent.Bytes, intent.SHA256); matches {
			retained, failErr := p.failAfterRename(ctx, req, intentRel, intent, mapped)
			if retained {
				settledQuota = true
			}
			return Receipt{}, failErr
		}
		retained, failErr := p.failWithIntent(ctx, req, intentRel, intent, mapped)
		if retained {
			settledQuota = true
		}
		return Receipt{}, failErr
	}
	if err := p.injectFault("after_rename"); err != nil {
		// Crash simulation: dest is now visible; intentReady enforces custody
		// at first visibility and keeps quota hold until recovery settles it.
		settledQuota = true
		return Receipt{}, err
	}

	// 9. Verify exact published bytes, digest, and file version; commit provenance;
	// settle quota once; persist intentPublished BEFORE recording outcome.
	return p.finalizePublishedRename(ctx, req, dest, intentRel, intent, &settledQuota)
}

func (p *Publisher) finalizePublishedRename(
	ctx context.Context,
	req PublishRequest,
	dest Destination,
	intentRel string,
	intent PublicationIntent,
	settledQuota *bool,
) (Receipt, error) {
	version, err := verifyPublishedRegularFile(req.ScratchRoot, dest.RelPath, intent.Bytes, intent.StagedIdentity, intent.SHA256)
	if err != nil {
		retained, failErr := p.failAfterRename(ctx, req, intentRel, intent, err)
		if retained {
			*settledQuota = true
		}
		return Receipt{}, failErr
	}
	if err := p.Provenance.Record(req.HostMetaRoot, buildOriginRecord(intent, version)); err != nil {
		retained, failErr := p.failAfterRename(ctx, req, intentRel, intent, err)
		if retained {
			*settledQuota = true
		}
		return Receipt{}, failErr
	}
	if p.Quota != nil {
		if err := p.Quota.Settle(ctx, req.SessionID, req.InvocationID, intent.Bytes); err != nil {
			retained, failErr := p.failAfterRename(ctx, req, intentRel, intent, err)
			if retained {
				*settledQuota = true
			}
			return Receipt{}, failErr
		}
	}
	*settledQuota = true

	receipt := buildReceipt(intent, version)
	outcome := NewExportSuccess(receipt)
	if intent.ResponseBody != "" {
		outcome.ResponseBody = intent.ResponseBody
	} else if req.FormatResponse != nil {
		body, fmtErr := req.FormatResponse(receipt)
		if fmtErr != nil {
			retained, failErr := p.failAfterRename(ctx, req, intentRel, intent, fmt.Errorf("format export response: %w", fmtErr))
			if retained {
				*settledQuota = true
			}
			return Receipt{}, failErr
		}
		outcome.ResponseBody = body
		intent.ResponseBody = body
	}
	intent.Receipt = &receipt
	intent.QuotaSettled = true
	intent.StagedCleanupDone = true
	intent.State = intentPublished
	if err := writeIntent(req.HostMetaRoot, intentRel, intent); err != nil {
		return receipt, fmt.Errorf("%w: persist published intent: %w", ErrOutcomePersistence, err)
	}
	if err := p.injectFault("after_published_intent"); err != nil {
		// Crash simulation before RecordExportOutcome: intentPublished preserves settlement.
		return receipt, err
	}

	// Record export outcome atomically (with full bounded ResponseBody) and
	// ONLY clear the durable intent on success.
	if err := p.recordOutcome(ctx, req.SessionID, req.InvocationID, outcome); err != nil {
		return receipt, fmt.Errorf("%w: %w", ErrOutcomePersistence, err)
	}
	_ = removeFile(req.HostMetaRoot, intentRel)
	return receipt, nil
}

func (p *Publisher) replayRecordedOccurrenceLocked(ctx context.Context, req PublishRequest) (Receipt, bool, error) {
	if lookup, ok := p.Outcomes.(OutcomeLookup); ok && lookup != nil {
		outcome, found, err := lookup.LookupExportOutcome(ctx, req.SessionID, req.InvocationID)
		if err != nil {
			return Receipt{}, true, err
		}
		if found {
			if outcome.Succeeded && outcome.Receipt != nil {
				return *outcome.Receipt, true, nil
			}
			return Receipt{}, true, fmt.Errorf("%w: %s (%s)", ErrRecordedExportFailed, outcome.ErrorCode, outcome.ErrorDetail)
		}
	}

	// Also reconcile any unsettled durable intent for this exact occurrence without
	// repeating the producer. Both session (shared) and occurrence (exclusive)
	// locks are already held by the caller.
	intentRel, intent, found, err := findIntentForOccurrence(req.HostMetaRoot, req.SessionID, req.InvocationID)
	if err != nil {
		return Receipt{}, true, err
	}
	if !found {
		return Receipt{}, false, nil
	}
	var rep RecoveryReport
	settled, recErr := p.recoverIntent(ctx, req.HostMetaRoot, req.ScratchRoot, intentRel, intent, &rep)
	if recErr != nil {
		return Receipt{}, true, recErr
	}
	if settled != nil && settled.Receipt != nil {
		return *settled.Receipt, true, nil
	}
	if settled != nil && settled.State == intentFailed {
		return Receipt{}, true, fmt.Errorf("%w: %s (%s)", ErrRecordedExportFailed, settled.FailureCode, settled.FailureDetail)
	}
	return Receipt{}, true, fmt.Errorf("%w: occurrence reconciled without receipt", ErrRecordedExportFailed)
}

func (p *Publisher) failBeforeStaging(ctx context.Context, req PublishRequest, destDisplay string, cause error) (Receipt, error) {
	failOutcome := NewExportFailure(destDisplay, cause)
	if req.FallbackResponse != nil {
		failOutcome.ResponseBody = req.FallbackResponse(cause)
	}
	if recErr := p.recordOutcome(ctx, req.SessionID, req.InvocationID, failOutcome); recErr != nil {
		// When post-consumption failure has a bounded fallback response and
		// outcome persistence fails before staging, write a durable intentFailed
		// record so replay/recovery reconciles the failure without re-executing
		// the producer or falling back to bare success.
		if failOutcome.ResponseBody != "" && strings.TrimSpace(req.HostMetaRoot) != "" && strings.TrimSpace(req.SessionID) != "" && strings.TrimSpace(req.InvocationID) != "" {
			intentID := uuid.NewString()
			stagedRel, _ := expectedStagedRel(intentID)
			failedIntent := PublicationIntent{
				IntentID:          intentID,
				SessionID:         req.SessionID,
				InvocationID:      req.InvocationID,
				DestRel:           strings.TrimPrefix(destDisplay, scratchVirtualPrefix),
				DisplayPath:       destDisplay,
				StagedRel:         stagedRel,
				Origin:            req.Origin,
				State:             intentFailed,
				StagedCleanupDone: true,
				FailureCode:       ErrorCode(cause),
				FailureDetail:     cause.Error(),
				ResponseBody:      failOutcome.ResponseBody,
			}
			_ = writeIntent(req.HostMetaRoot, intentsSubdir+"/"+intentID+".json", failedIntent)
		}
		return Receipt{}, errors.Join(cause, fmt.Errorf("%w: %w", ErrOutcomePersistence, recErr))
	}
	return Receipt{}, cause
}

// RecordTerminalDenial durably records an authorization denial outcome so a
// previously denied settlement cannot later become a successful write even if
// policy is relaxed. If Outcomes.RecordExportOutcome fails (e.g. SQLite
// interruption), it persists a durable intentFailed record under hostMetaRoot
// so subsequent LookupReplay/Recover still observes the terminal denial.
func (p *Publisher) RecordTerminalDenial(ctx context.Context, hostMetaRoot, sessionID, invocationID, destRel, responseBody string, cause error) error {
	if p == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(invocationID) == "" {
		return nil
	}
	destDisplay := SafeScratchDestDisplay(destRel)
	failOutcome := NewExportFailure(destDisplay, cause)
	failOutcome.ResponseBody = responseBody
	recErr := p.recordOutcome(ctx, sessionID, invocationID, failOutcome)
	if recErr == nil {
		return nil
	}
	if strings.TrimSpace(hostMetaRoot) != "" {
		// Never add a conflicting intentFailed if a terminal published/failed
		// intent is already durably recorded for this exact occurrence.
		if _, existing, foundExisting, _ := findIntentForOccurrence(hostMetaRoot, sessionID, invocationID); foundExisting &&
			(existing.State == intentPublished || existing.State == intentFailed) {
			return recErr
		}
		intentID := uuid.NewString()
		stagedRel, _ := expectedStagedRel(intentID)
		failedIntent := PublicationIntent{
			IntentID:          intentID,
			SessionID:         sessionID,
			InvocationID:      invocationID,
			DestRel:           destRel,
			DisplayPath:       destDisplay,
			StagedRel:         stagedRel,
			State:             intentFailed,
			StagedCleanupDone: true,
			FailureCode:       ErrorCode(cause),
			FailureDetail:     SafeRejectDetail(cause),
			ResponseBody:      responseBody,
		}
		if wErr := writeIntent(hostMetaRoot, intentsSubdir+"/"+intentID+".json", failedIntent); wErr != nil {
			return errors.Join(recErr, wErr)
		}
	}
	return recErr
}

func (p *Publisher) failWithIntent(ctx context.Context, req PublishRequest, intentRel string, intent PublicationIntent, cause error) (bool, error) {
	cleanupErr := removeStagedFile(req.ScratchRoot, intent.StagedRel, intent.StagedIdentity, intent.SHA256, intent.StagedStat)
	cleaned := cleanupErr == nil || errors.Is(cleanupErr, fs.ErrNotExist)

	failOutcome := NewExportFailure(intent.DisplayPath, cause)
	if req.FallbackResponse != nil {
		failOutcome.ResponseBody = req.FallbackResponse(cause)
	}
	intent.State = intentFailed
	intent.StagedCleanupDone = cleaned
	intent.FailureCode = ErrorCode(cause)
	intent.FailureDetail = cause.Error()
	intent.ResponseBody = failOutcome.ResponseBody
	persistErr := writeIntent(req.HostMetaRoot, intentRel, intent)

	// Reconcile quota around actual retained state: if staged bytes remain on
	// disk (e.g. cleanup failed or identity was unbound), hold them immediately
	// even if ctx was cancelled.
	holdCtx := context.WithoutCancel(ctx)
	retained, holdErr := p.reconcileIntentQuota(holdCtx, req.ScratchRoot, intent)

	recErr := p.recordOutcome(ctx, req.SessionID, req.InvocationID, failOutcome)
	var errs []error
	errs = append(errs, cause)
	if holdErr != nil {
		errs = append(errs, holdErr)
	}
	if persistErr != nil {
		errs = append(errs, fmt.Errorf("%w: persist failed intent: %w", ErrOutcomePersistence, persistErr))
	}
	if recErr != nil {
		errs = append(errs, fmt.Errorf("%w: %w", ErrOutcomePersistence, recErr))
	}
	if !cleaned {
		errs = append(errs, fmt.Errorf("%w: %w", ErrCleanupFailed, cleanupErr))
	}
	if len(errs) > 1 {
		return retained, errors.Join(errs...)
	}
	_ = removeFile(req.HostMetaRoot, intentRel)
	return retained, cause
}

func (p *Publisher) failAfterRename(ctx context.Context, req PublishRequest, intentRel string, intent PublicationIntent, cause error) (bool, error) {
	// Transition durably to intentFailed with PostRename=true so recovery across
	// restart never contradicts the failure outcome already delivered, while
	// ensuring retained bytes stay held immediately, are charged once, and
	// conservative custody persists durably even after the failed intent is cleared.
	failOutcome := NewExportFailure(intent.DisplayPath, cause)
	if req.FallbackResponse != nil {
		failOutcome.ResponseBody = req.FallbackResponse(cause)
	}
	intent.State = intentFailed
	intent.PostRename = true
	intent.StagedCleanupDone = true
	intent.FailureCode = ErrorCode(cause)
	intent.FailureDetail = cause.Error()
	intent.ResponseBody = failOutcome.ResponseBody

	if matches, _ := verifyFileMatchesIntent(req.ScratchRoot, intent.DestRel, intent.StagedIdentity, intent.Bytes, intent.SHA256); matches {
		_ = p.recordConservativePostRenameProvenance(req.HostMetaRoot, req.ScratchRoot, intent)
	}
	holdCtx := context.WithoutCancel(ctx)
	retained, holdErr := p.reconcileIntentQuota(holdCtx, req.ScratchRoot, intent)

	var errs []error
	errs = append(errs, cause)
	if holdErr != nil {
		errs = append(errs, holdErr)
	}
	if persistErr := writeIntent(req.HostMetaRoot, intentRel, intent); persistErr != nil {
		errs = append(errs, fmt.Errorf("%w: persist post-rename failure intent: %w", ErrOutcomePersistence, persistErr))
		return retained, errors.Join(errs...)
	}
	if recErr := p.recordOutcome(ctx, req.SessionID, req.InvocationID, failOutcome); recErr != nil {
		errs = append(errs, fmt.Errorf("%w: %w", ErrOutcomePersistence, recErr))
		return retained, errors.Join(errs...)
	}
	return retained, errors.Join(errs...)
}

func (p *Publisher) recordConservativePostRenameProvenance(hostMetaRoot, scratchRoot string, intent PublicationIntent) error {
	version, err := verifyPublishedRegularFile(scratchRoot, intent.DestRel, intent.Bytes, intent.StagedIdentity, intent.SHA256)
	if err != nil {
		version = FileVersion{EntryIdentity: intent.StagedIdentity}
	}
	rec := buildOriginRecord(intent, version)
	rec.ExactMappingValid = false
	rec.Custody = conservativeMutatedCustody(rec.Custody, rec.ExternalUntrusted)
	for i := range rec.Ranges {
		rec.Ranges[i].ExactMapping = false
	}
	return p.Provenance.Record(hostMetaRoot, rec)
}

func (p *Publisher) recordOutcome(ctx context.Context, sessionID, invocationID string, outcome ExportOutcome) error {
	if p == nil || p.Outcomes == nil {
		return nil
	}
	return p.Outcomes.RecordExportOutcome(ctx, sessionID, invocationID, outcome)
}

func (p *Publisher) injectFault(stage string) error {
	if p == nil || p.faultHook == nil {
		return nil
	}
	return p.faultHook(stage)
}

func buildReceipt(intent PublicationIntent, version FileVersion) Receipt {
	return Receipt{
		SavedPath:         intent.DisplayPath,
		RelPath:           intent.DestRel,
		Format:            intent.Format,
		Bytes:             intent.Bytes,
		SHA256:            intent.SHA256,
		Complete:          intent.Complete,
		Lines:             cloneInt64Ptr(intent.Lines),
		Rows:              cloneInt64Ptr(intent.Rows),
		OriginalTotal:     cloneInt64Ptr(intent.OriginalTotal),
		ProducerTruncated: intent.ProducerTruncated,
		ExportTruncated:   intent.ExportTruncated,
		Continuation:      intent.Continuation,
		FileVersion:       version,
	}
}

func writeIntent(hostMetaRoot, intentRel string, intent PublicationIntent) error {
	data, err := json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("marshal publication intent: %w", err)
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: hostMetaRoot, Rel: filepath.FromSlash(intentRel)},
		Source:   bytes.NewReader(data),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

func verifyStagedRegularFile(scratchRoot, stagedRel string, expectedBytes int64) (string, *scratch.StatFingerprint, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(stagedRel, false, nil)
	if err != nil {
		return "", nil, err
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return "", nil, fmt.Errorf("%w: staged file verification failed", ErrProvenanceMismatch)
	}
	f, err := root.Open(stagedRel)
	if err != nil {
		return "", nil, err
	}
	info, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil {
		return "", nil, statErr
	}
	id, err := fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(stagedRel)))
	if err != nil {
		return "", nil, err
	}
	var fpPtr *scratch.StatFingerprint
	if fp, ok := scratch.StatFingerprintFromInfo(info); ok {
		fpPtr = &fp
	}
	return id, fpPtr, nil
}

func verifyPublishedRegularFile(scratchRoot, destRel string, expectedBytes int64, expectedIdentity, expectedSHA string) (FileVersion, error) {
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
	if info.Size() != expectedBytes {
		return FileVersion{}, fmt.Errorf("%w: published size %d differs from staged %d", ErrProvenanceMismatch, info.Size(), expectedBytes)
	}
	version, err := captureFileVersion(filepath.Join(scratchRoot, filepath.FromSlash(destRel)), info)
	if err != nil {
		return FileVersion{}, err
	}
	if expectedIdentity != "" && !fspath.SameEntryAcrossRestart(expectedIdentity, version.EntryIdentity) {
		return FileVersion{}, fmt.Errorf("%w: published entry identity differs from staged file", ErrProvenanceMismatch)
	}
	if expectedSHA != "" {
		digest, err := hashReader(f)
		if err != nil || digest != expectedSHA {
			return FileVersion{}, fmt.Errorf("%w: published digest differs from staged file", ErrProvenanceMismatch)
		}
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
		if _, preflightErr := PreflightDestination(scratchRoot, dest.RelPath); preflightErr != nil {
			return preflightErr
		}
		return fmt.Errorf("%w: %s", ErrDestinationExists, dest.RelPath)
	}
	return err
}

// removeStagedFile deletes ONLY the exact validated private staging path whose
// held descriptor identity (via fspath.FileIdentity), stat fingerprint, and
// SHA-256 all match the recorded staged file. It fails closed whenever
// expectedIdentity or expectedStat is absent, so a file is never deleted merely
// because its contents match (including same-byte different-inode replacements
// before or after identity binding).
func removeStagedFile(scratchRoot, stagedRel, expectedIdentity, expectedSHA string, expectedStat *scratch.StatFingerprint) error {
	if expectedIdentity == "" || expectedStat == nil {
		// If staging failed before any temp entry was created, nothing exists to clean up.
		if _, err := os.Lstat(filepath.Join(scratchRoot, filepath.FromSlash(stagedRel))); errors.Is(err, fs.ErrNotExist) {
			return fs.ErrNotExist
		}
		return fmt.Errorf("%w: missing bound staged identity or stat fingerprint", ErrProvenanceMismatch)
	}
	return fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(stagedRel)},
		BeforeCommit: func(target fseffect.Target) error {
			info, err := target.Lstat()
			if err != nil || !info.Mode().IsRegular() {
				return ErrProvenanceMismatch
			}
			liveFP, ok := scratch.StatFingerprintFromInfo(info)
			if !ok ||
				liveFP.Dev != expectedStat.Dev ||
				liveFP.Ino != expectedStat.Ino ||
				liveFP.Size != expectedStat.Size ||
				liveFP.Mode != expectedStat.Mode ||
				liveFP.MtimeSec != expectedStat.MtimeSec ||
				liveFP.MtimeNsec != expectedStat.MtimeNsec {
				return ErrProvenanceMismatch
			}
			f, err := target.Open()
			if err != nil {
				return ErrProvenanceMismatch
			}
			defer func() { _ = f.Close() }()
			actualID, idErr := fspath.FileIdentity(f)
			if idErr != nil || !fspath.SameEntryAcrossRestart(expectedIdentity, actualID) {
				return ErrProvenanceMismatch
			}
			if expectedSHA != "" {
				digest, hashErr := hashReader(f)
				if hashErr != nil || digest != expectedSHA {
					return ErrProvenanceMismatch
				}
			}
			return nil
		},
	})
}

func removeFile(root, rel string) error {
	err := fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: root, Rel: filepath.FromSlash(rel)},
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func findIntentForOccurrence(hostMetaRoot, sessionID, invocationID string) (string, PublicationIntent, bool, error) {
	intentsDirAbs := filepath.Join(hostMetaRoot, intentsSubdir)
	entries, err := os.ReadDir(intentsDirAbs)
	if errors.Is(err, fs.ErrNotExist) {
		return "", PublicationIntent{}, false, nil
	}
	if err != nil {
		return "", PublicationIntent{}, false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		rel := intentsSubdir + "/" + entry.Name()
		intent, loadErr := loadIntent(hostMetaRoot, rel)
		if loadErr != nil {
			continue
		}
		if intent.SessionID == sessionID && intent.InvocationID == invocationID {
			return rel, intent, true, nil
		}
	}
	return "", PublicationIntent{}, false, nil
}
