package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// RecoveryReport summarizes intent-driven scratch export recovery actions.
type RecoveryReport struct {
	CompletedPublications []string
	ReconciledOutcomes    []string
	RemovedAbandonedTemps []string
	RejectedOrphans       []string
	PreservedFailures     []string
	SkippedOtherSessions  []string
}

// Recover inspects ONLY recorded host-owned publication intents under
// hostMetaRoot for sessionID, serialized per session to prevent concurrent
// recovery races. It completes checked ready publications, reconciles unsettled
// outcomes, settles quota exactly once, and removes ONLY abandoned temp files
// matching the exact validated private path and entry identity. When cleanup or
// outcome persistence fails, recovery evidence is preserved on disk.
func (p *Publisher) Recover(ctx context.Context, hostMetaRoot, scratchRoot, sessionID string) (RecoveryReport, error) {
	var report RecoveryReport
	hostMetaRoot = strings.TrimSpace(hostMetaRoot)
	scratchRoot = strings.TrimSpace(scratchRoot)
	sessionID = strings.TrimSpace(sessionID)
	if scratchRoot == "" || sessionID == "" {
		return report, fmt.Errorf("%w: scratch root and session id are required", ErrInvalidDestination)
	}
	if err := validateHostMetaRoot(hostMetaRoot, scratchRoot); err != nil {
		return report, err
	}

	unlock := lockSessionExclusive(hostMetaRoot, sessionID)
	defer unlock()

	intentsDirAbs := filepath.Join(hostMetaRoot, intentsSubdir)
	entries, err := os.ReadDir(intentsDirAbs)
	if errors.Is(err, fs.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, err
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		intentRel := intentsSubdir + "/" + name
		intent, loadErr := loadIntent(hostMetaRoot, intentRel)
		if loadErr != nil {
			// Preserve corrupt recovery evidence rather than discarding it silently.
			report.RejectedOrphans = append(report.RejectedOrphans, intentRel)
			continue
		}
		if intent.SessionID != sessionID {
			report.SkippedOtherSessions = append(report.SkippedOtherSessions, intent.IntentID)
			continue
		}
		if _, err := p.recoverIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, &report); err != nil {
			return report, err
		}
	}
	return report, nil
}

func (p *Publisher) recoverIntent(
	ctx context.Context,
	hostMetaRoot, scratchRoot, intentRel string,
	intent PublicationIntent,
	report *RecoveryReport,
) (*PublicationIntent, error) {
	// Bind cleanup strictly to the exact validated private staging path for intent.IntentID.
	wantStagedRel, err := expectedStagedRel(intent.IntentID)
	if err != nil || intent.StagedRel != wantStagedRel {
		report.RejectedOrphans = append(report.RejectedOrphans, intent.IntentID)
		return &intent, nil //nolint:nilerr // invalid staging path is recorded in RejectedOrphans rather than aborting recovery
	}

	switch intent.State {
	case intentPublished:
		return p.recoverPublishedIntent(ctx, hostMetaRoot, intentRel, intent, report)
	case intentFailed:
		return p.recoverFailedIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
	case intentStaging:
		return p.recoverStagingIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
	case intentReady:
		return p.recoverReadyIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
	default:
		report.RejectedOrphans = append(report.RejectedOrphans, intent.IntentID)
		return &intent, nil
	}
}

func (p *Publisher) recoverPublishedIntent(
	ctx context.Context,
	hostMetaRoot, intentRel string,
	intent PublicationIntent,
	report *RecoveryReport,
) (*PublicationIntent, error) {
	if intent.Receipt == nil {
		report.RejectedOrphans = append(report.RejectedOrphans, intent.IntentID)
		return &intent, nil
	}
	// Do NOT recreate a missing working copy; settle quota once and reconcile outcome.
	if !intent.QuotaSettled && p.Quota != nil {
		if err := p.Quota.Settle(ctx, intent.SessionID, intent.InvocationID, intent.Bytes); err != nil {
			report.PreservedFailures = append(report.PreservedFailures, intent.IntentID)
			return &intent, nil //nolint:nilerr // quota settlement failure preserves intent in PreservedFailures for retry
		}
		intent.QuotaSettled = true
		if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
			return &intent, err
		}
	}
	outcome := NewExportSuccess(*intent.Receipt)
	outcome.ResponseBody = intent.ResponseBody
	if err := p.recordOutcome(ctx, intent.SessionID, intent.InvocationID, outcome); err != nil {
		// Preserve durable intent until outcome recording succeeds.
		report.PreservedFailures = append(report.PreservedFailures, intent.IntentID)
		return &intent, fmt.Errorf("%w: %w", ErrOutcomePersistence, err)
	}
	if err := removeFile(hostMetaRoot, intentRel); err != nil {
		return &intent, err
	}
	report.ReconciledOutcomes = append(report.ReconciledOutcomes, intent.InvocationID)
	return &intent, nil
}

func (p *Publisher) recoverFailedIntent(
	ctx context.Context,
	hostMetaRoot, scratchRoot, intentRel string,
	intent PublicationIntent,
	report *RecoveryReport,
) (*PublicationIntent, error) {
	if !intent.StagedCleanupDone {
		cleaned, err := p.cleanupGuardedTemp(scratchRoot, intent)
		if err != nil {
			if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
				return &intent, holdErr
			}
			report.PreservedFailures = append(report.PreservedFailures, intent.IntentID)
			return &intent, nil
		}
		if cleaned {
			intent.StagedCleanupDone = true
			if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
				return &intent, err
			}
			report.RemovedAbandonedTemps = append(report.RemovedAbandonedTemps, intent.StagedRel)
		}
	}
	// If failure happened after rename and our exact file is still retained at
	// DestRel (never touching a subsequent unrelated replacement), ensure
	// durable conservative custody and exact-once quota settlement BEFORE
	// clearing the failed intent. Otherwise release any hold when nothing remains.
	if intent.PostRename {
		if matches, _ := verifyFileMatchesIntent(scratchRoot, intent.DestRel, intent.StagedIdentity, intent.Bytes, intent.SHA256); matches {
			if err := p.recordConservativePostRenameProvenance(hostMetaRoot, scratchRoot, intent); err != nil {
				if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
					return &intent, holdErr
				}
				report.PreservedFailures = append(report.PreservedFailures, intent.IntentID)
				return &intent, nil
			}
			if !intent.QuotaSettled && p.Quota != nil {
				if err := p.Quota.Settle(ctx, intent.SessionID, intent.InvocationID, intent.Bytes); err != nil {
					if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
						return &intent, holdErr
					}
					report.PreservedFailures = append(report.PreservedFailures, intent.IntentID)
					return &intent, nil
				}
				intent.QuotaSettled = true
				if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
					return &intent, err
				}
			}
		} else if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
			return &intent, holdErr
		}
	} else if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
		return &intent, holdErr
	}
	outcome := ExportOutcome{
		Destination:  intent.DisplayPath,
		Succeeded:    false,
		ResponseBody: intent.ResponseBody,
		ErrorCode:    intent.FailureCode,
		ErrorDetail:  intent.FailureDetail,
	}
	if err := p.recordOutcome(ctx, intent.SessionID, intent.InvocationID, outcome); err != nil {
		report.PreservedFailures = append(report.PreservedFailures, intent.IntentID)
		return &intent, fmt.Errorf("%w: %w", ErrOutcomePersistence, err)
	}
	if err := removeFile(hostMetaRoot, intentRel); err != nil {
		return &intent, err
	}
	report.ReconciledOutcomes = append(report.ReconciledOutcomes, intent.InvocationID)
	return &intent, nil
}

func (p *Publisher) recoverStagingIntent(
	ctx context.Context,
	hostMetaRoot, scratchRoot, intentRel string,
	intent PublicationIntent,
	report *RecoveryReport,
) (*PublicationIntent, error) {
	cleaned, err := p.cleanupGuardedTemp(scratchRoot, intent)
	if err != nil {
		// Identity mismatch (substituted file) or pre-binding ambiguous entry:
		// never delete an unrelated replacement, never discard recovery evidence,
		// and maintain a conservative quota hold for the unresolved on-disk bytes
		// so another invocation cannot consume them before or after restart.
		if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
			return &intent, holdErr
		}
		report.RejectedOrphans = append(report.RejectedOrphans, intent.StagedRel)
		return &intent, nil
	}
	if cleaned {
		report.RemovedAbandonedTemps = append(report.RemovedAbandonedTemps, intent.StagedRel)
	}
	if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
		return &intent, holdErr
	}

	intent.State = intentFailed
	intent.StagedCleanupDone = true
	if intent.FailureCode == "" {
		intent.FailureCode = "SCRATCH_EXPORT_INTERRUPTED"
		intent.FailureDetail = "export interrupted during staging"
	}
	if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
		return &intent, err
	}
	return p.recoverFailedIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
}

func (p *Publisher) recoverReadyIntent(
	ctx context.Context,
	hostMetaRoot, scratchRoot, intentRel string,
	intent PublicationIntent,
	report *RecoveryReport,
) (*PublicationIntent, error) {
	if intent.StagedIdentity == "" || intent.SHA256 == "" {
		report.RejectedOrphans = append(report.RejectedOrphans, intent.IntentID)
		return &intent, nil
	}

	stagedMatches, stagedExists := verifyFileMatchesIntent(scratchRoot, intent.StagedRel, intent.StagedIdentity, intent.Bytes, intent.SHA256)
	if stagedExists {
		if !stagedMatches {
			// Original-file substitution or tampered staged file: never delete
			// an unrelated replacement, preserve recovery evidence, and maintain
			// a conservative quota hold for the unresolved on-disk bytes.
			if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
				return &intent, holdErr
			}
			report.RejectedOrphans = append(report.RejectedOrphans, intent.StagedRel)
			return &intent, nil
		}
		// Destination must still be valid and unoccupied to complete checked publication.
		if _, err := PreflightDestination(scratchRoot, intent.DestRel); err != nil {
			return p.failReadyDuringRecovery(ctx, hostMetaRoot, scratchRoot, intentRel, intent, err, report)
		}
		if err := p.relocateDestination(
			fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(intent.StagedRel)},
			fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(intent.DestRel)},
			intent.StagedIdentity,
		); err != nil {
			return p.failReadyDuringRecovery(ctx, hostMetaRoot, scratchRoot, intentRel, intent, err, report)
		}
		return p.finalizeRecoveredPublication(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
	}

	// Staged file is gone: check whether the rename already succeeded before crash.
	destMatches, _ := verifyFileMatchesIntent(scratchRoot, intent.DestRel, intent.StagedIdentity, intent.Bytes, intent.SHA256)
	if destMatches {
		return p.finalizeRecoveredPublication(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
	}

	// Never serve an orphaned or substituted file as verified content.
	// Release any quota hold if neither staged nor matching destination remains.
	if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
		return &intent, holdErr
	}
	report.RejectedOrphans = append(report.RejectedOrphans, intent.DestRel)
	intent.State = intentFailed
	intent.StagedCleanupDone = true
	intent.FailureCode = ErrorCode(ErrProvenanceMismatch).String()
	intent.FailureDetail = "orphaned or substituted destination did not match recorded publication intent"
	if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
		return &intent, err
	}
	return p.recoverFailedIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
}

func (p *Publisher) finalizeRecoveredPublication(
	ctx context.Context,
	hostMetaRoot, scratchRoot, intentRel string,
	intent PublicationIntent,
	report *RecoveryReport,
) (*PublicationIntent, error) {
	version, err := verifyPublishedRegularFile(scratchRoot, intent.DestRel, intent.Bytes, intent.StagedIdentity, intent.SHA256)
	if err != nil {
		report.RejectedOrphans = append(report.RejectedOrphans, intent.DestRel)
		return &intent, nil //nolint:nilerr // verification mismatch is recorded in RejectedOrphans rather than aborting recovery
	}
	if err := p.Provenance.Record(hostMetaRoot, buildOriginRecord(intent, version)); err != nil {
		return &intent, err
	}
	if !intent.QuotaSettled && p.Quota != nil {
		if err := p.Quota.Settle(ctx, intent.SessionID, intent.InvocationID, intent.Bytes); err != nil {
			return &intent, err
		}
		intent.QuotaSettled = true
	}
	receipt := buildReceipt(intent, version)
	intent.Receipt = &receipt
	intent.StagedCleanupDone = true
	intent.State = intentPublished
	if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
		return &intent, err
	}
	report.CompletedPublications = append(report.CompletedPublications, intent.DestRel)
	return p.recoverPublishedIntent(ctx, hostMetaRoot, intentRel, intent, report)
}

func (p *Publisher) failReadyDuringRecovery(
	ctx context.Context,
	hostMetaRoot, scratchRoot, intentRel string,
	intent PublicationIntent,
	cause error,
	report *RecoveryReport,
) (*PublicationIntent, error) {
	// If relocation failed after rename (e.g. directory sync error), our proved
	// file is already visible at DestRel: preserve PostRename custody and quota
	// settlement instead of dropping provenance or releasing quota.
	if matches, _ := verifyFileMatchesIntent(scratchRoot, intent.DestRel, intent.StagedIdentity, intent.Bytes, intent.SHA256); matches {
		intent.PostRename = true
		intent.State = intentFailed
		intent.StagedCleanupDone = true
		intent.FailureCode = ErrorCode(cause).String()
		intent.FailureDetail = cause.Error()
		if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
			return &intent, err
		}
		return p.recoverFailedIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
	}
	cleaned, err := p.cleanupGuardedTemp(scratchRoot, intent)
	if err != nil {
		if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
			return &intent, holdErr
		}
		report.PreservedFailures = append(report.PreservedFailures, intent.IntentID)
		return &intent, nil
	}
	if cleaned {
		report.RemovedAbandonedTemps = append(report.RemovedAbandonedTemps, intent.StagedRel)
	}
	if _, holdErr := p.reconcileIntentQuota(ctx, scratchRoot, intent); holdErr != nil {
		return &intent, holdErr
	}
	intent.State = intentFailed
	intent.StagedCleanupDone = true
	intent.FailureCode = ErrorCode(cause).String()
	intent.FailureDetail = cause.Error()
	if err := writeIntent(hostMetaRoot, intentRel, intent); err != nil {
		return &intent, err
	}
	return p.recoverFailedIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, report)
}

func (p *Publisher) cleanupGuardedTemp(scratchRoot string, intent PublicationIntent) (removed bool, err error) {
	if intent.StagedIdentity == "" || intent.StagedStat == nil {
		// Before identity + stat fingerprint binding, any existing file at
		// StagedRel is ambiguous (cannot distinguish from a same-byte
		// different-inode replacement). Fail closed and preserve evidence;
		// only succeed if absent.
		root, openErr := fseffect.OpenReadRoot(scratchRoot)
		if openErr != nil {
			return false, openErr
		}
		defer func() { _ = root.Close() }()
		_, statErr := root.Stat(intent.StagedRel, false, nil)
		if errors.Is(statErr, fs.ErrNotExist) {
			return false, nil
		}
		return false, ErrProvenanceMismatch
	}
	err = removeStagedFile(scratchRoot, intent.StagedRel, intent.StagedIdentity, intent.SHA256, intent.StagedStat)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// retainedBytesForIntent inspects scratchRoot for any on-disk bytes still
// associated with intent (either at StagedRel or, for post-rename/ready
// intents, matching our entry at DestRel).
func retainedBytesForIntent(scratchRoot string, intent PublicationIntent) (int64, bool) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return intent.Bytes, true
	}
	defer func() { _ = root.Close() }()

	if intent.StagedRel != "" {
		if st, statErr := root.Stat(intent.StagedRel, false, nil); statErr == nil {
			return max(intent.Bytes, st.Size), true
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return intent.Bytes, true
		}
	}
	if intent.PostRename || intent.State == intentReady {
		if matches, _ := verifyFileMatchesIntent(scratchRoot, intent.DestRel, intent.StagedIdentity, intent.Bytes, intent.SHA256); matches {
			return intent.Bytes, true
		}
	}
	return 0, false
}

// reconcileIntentQuota centralizes quota accounting around retained on-disk
// state: it places/refreshes an idempotent conservative hold when bytes remain
// on disk (checking and returning any Hold error), and releases any hold when
// nothing remains.
func (p *Publisher) reconcileIntentQuota(ctx context.Context, scratchRoot string, intent PublicationIntent) (bool, error) {
	heldBytes, exists := retainedBytesForIntent(scratchRoot, intent)
	if p == nil || p.Quota == nil {
		return exists, nil
	}
	if !exists {
		p.Quota.ReleaseHold(intent.SessionID, intent.InvocationID)
		return false, nil
	}
	if err := p.Quota.Hold(ctx, intent.SessionID, intent.InvocationID, heldBytes); err != nil {
		return true, err
	}
	return true, nil
}

func loadIntent(hostMetaRoot, intentRel string) (PublicationIntent, error) {
	root, err := fseffect.OpenReadRoot(hostMetaRoot)
	if err != nil {
		return PublicationIntent{}, err
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(intentRel)
	if err != nil {
		return PublicationIntent{}, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return PublicationIntent{}, err
	}
	var intent PublicationIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return PublicationIntent{}, err
	}
	if intent.IntentID == "" || intent.SessionID == "" || intent.InvocationID == "" || intent.DestRel == "" || intent.StagedRel == "" {
		return PublicationIntent{}, ErrProvenanceMismatch
	}
	return intent, nil
}

func verifyFileMatchesIntent(scratchRoot, relPath, expectedIdentity string, expectedBytes int64, expectedSHA string) (matches bool, exists bool) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return false, false
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(relPath, false, nil)
	if err != nil {
		return false, !errors.Is(err, fs.ErrNotExist)
	}
	if !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != expectedBytes {
		return false, true
	}
	actualIdentity, err := fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(relPath)))
	if err != nil || !fspath.SameEntryAcrossRestart(expectedIdentity, actualIdentity) {
		return false, true
	}
	f, err := root.Open(relPath)
	if err != nil {
		return false, true
	}
	defer func() { _ = f.Close() }()

	digest, err := hashReader(f)
	if err != nil || digest != expectedSHA {
		return false, true
	}
	return true, true
}
