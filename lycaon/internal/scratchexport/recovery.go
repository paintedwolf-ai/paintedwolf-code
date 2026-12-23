package scratchexport

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
)

// Recover settles every export of sessionID that a stop of the host left
// unfinished. A result that was ready becomes visible only if authorize still
// allows it. An intent that cannot be read is kept.
func (p *Publisher) Recover(ctx context.Context, hostMetaRoot, scratchRoot, sessionID string, authorize RecoveryAuthorizer) error {
	at, err := newExportFolders(scratchRoot, hostMetaRoot)
	if err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("%w: session id is required", ErrInvalidDestination)
	}
	unlock, err := lockFolder(ctx, at.scratch)
	if err != nil {
		return err
	}
	defer unlock()
	names, err := intentNames(at.meta, func(string) bool { return true })
	if err != nil {
		return err
	}
	var failures []error
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		intent, found, err := readIntent(at.meta, name)
		if err != nil {
			slog.WarnContext(ctx, "scratch export: read an unfinished export", "session_id", sessionID, "error", err)
			continue
		}
		if !found || intent.SessionID != sessionID {
			continue
		}
		var asCalled WriteAuthorizer
		if authorize != nil {
			asCalled = func(ctx context.Context, dest scratch.Destination) error {
				return authorize(ctx, intent.SurfaceID, dest)
			}
		}
		if _, _, err := p.settleRecorded(ctx, at, intent.SessionID, intent.InvocationID, asCalled); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// settleRecorded answers for an invocation that already exported, finishing
// what an interruption left open. settled is false when the invocation has no
// export or its outcome could not be decided; the error then says why. An error
// with settled means a record could not be written.
func (p *Publisher) settleRecorded(ctx context.Context, at exportFolders, sessionID, invocationID string, authorize WriteAuthorizer) (outcome ExportOutcome, settled bool, err error) {
	recorded, found, err := p.lookupOutcome(ctx, sessionID, invocationID)
	if err != nil {
		return ExportOutcome{}, false, err
	}
	intent, open, err := findIntentForOccurrence(at.meta, sessionID, invocationID)
	if err != nil && !found {
		return ExportOutcome{}, false, err
	}
	switch {
	case !open:
		return recorded, found, nil
	case found && recorded.Succeeded && recorded.Receipt != nil:
		intent.Receipt = recorded.Receipt
		_, err = p.recordPublished(ctx, at, intent)
		return recorded, true, err
	case found:
		intent.Renamed = intent.Renamed || intent.State == intentReady && leftStaging(at, intent)
		intent.State = intentFailed
		intent.FailureCode, intent.FailureDetail, intent.ResponseBody = recorded.ErrorCode, recorded.ErrorDetail, recorded.ResponseBody
		_, err = p.settleFailed(ctx, at, intent)
		return recorded, true, err
	}
	switch intent.State {
	case intentPublished:
		if intent.Receipt == nil {
			return ExportOutcome{}, false, fmt.Errorf("published export: %w", errRecordUnreadable)
		}
		outcome, err = p.recordPublished(ctx, at, intent)
	case intentFailed:
		outcome, err = p.settleFailed(ctx, at, intent)
	case intentStaging:
		outcome, err = p.settleFailed(ctx, at, intent.failed(ErrInterrupted, ""))
	case intentReady:
		return p.settleReady(ctx, at, intent, authorize)
	default:
		return ExportOutcome{}, false, fmt.Errorf("export state %q: %w", intent.State, errRecordUnreadable)
	}
	return outcome, true, err
}

// settleReady finishes an export that stopped with its file staged or just
// renamed.
func (p *Publisher) settleReady(ctx context.Context, at exportFolders, intent PublicationIntent, authorize WriteAuthorizer) (ExportOutcome, bool, error) {
	if visible, _ := verifyFileMatchesIntent(at.scratch, intent.DestRel, intent); !visible {
		matches, staged := verifyFileMatchesIntent(at.scratch, intent.stagedRel(), intent)
		var cause error
		switch {
		case matches:
			cause = p.makeVisible(ctx, at, intent, authorize)
			if cause != nil && ctx.Err() != nil {
				return ExportOutcome{}, false, ctx.Err()
			}
			if errors.Is(cause, ErrAuthorityUnavailable) {
				return ExportOutcome{}, false, cause
			}
		case staged:
			cause = fmt.Errorf("%w: the staged file changed", ErrProvenanceMismatch)
		default:
			cause = fmt.Errorf("%w: the staged file is gone", ErrProvenanceMismatch)
			intent.Renamed = leftStaging(at, intent)
		}
		if cause != nil {
			outcome, err := p.settleFailed(ctx, at, intent.failed(cause, ""))
			return outcome, true, err
		}
	}
	outcome, err := p.settleVisible(ctx, at, intent)
	if err != nil && !outcome.Succeeded {
		intent.Renamed = leftStaging(at, intent)
		outcome, err = p.settleFailed(ctx, at, intent.failed(err, ""))
	}
	return outcome, true, err
}

// leftStaging reports whether the staged file is gone and something is at the
// destination, so what is there may have come from this export.
func leftStaging(at exportFolders, intent PublicationIntent) bool {
	_, staged := verifyFileMatchesIntent(at.scratch, intent.stagedRel(), intent)
	_, occupied := verifyFileMatchesIntent(at.scratch, intent.DestRel, intent)
	return occupied && !staged
}

// verifyFileMatchesIntent reports whether relPath is the very file intent
// staged, and whether anything is there at all.
func verifyFileMatchesIntent(scratchRoot, relPath string, intent PublicationIntent) (matches bool, exists bool) {
	return holdsSavedFile(scratchRoot, relPath, intent.StagedIdentity, intent.SHA256, intent.Bytes)
}

// holdsSavedFile reports whether relPath still is the file an export saved: the
// same entry with the same bytes. Only the digest shows that; a file's times and
// size do not.
func holdsSavedFile(scratchRoot, relPath, identity, wantDigest string, size int64) (matches bool, exists bool) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return false, false
	}
	defer func() { _ = root.Close() }()

	st, err := root.Stat(relPath, false, nil)
	if err != nil {
		return false, !errors.Is(err, fs.ErrNotExist)
	}
	if identity == "" || !st.Mode.IsRegular() || (st.POSIX && st.Links != 1) || st.Size != size {
		return false, true
	}
	actualIdentity, err := fspath.EntryIdentity(filepath.Join(scratchRoot, filepath.FromSlash(relPath)))
	if err != nil || !fspath.SameEntryAcrossRestart(identity, actualIdentity) {
		return false, true
	}
	f, err := root.Open(relPath)
	if err != nil {
		return false, true
	}
	defer func() { _ = f.Close() }()

	digest, err := hashReader(f)
	return err == nil && digest == wantDigest, true
}
