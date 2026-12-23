package scratchexport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// settleVisible records an export whose file is visible. The file is saved
// whatever happens here, so a record that cannot be written keeps the intent
// and never changes the outcome. The only failure is a destination that does
// not hold the saved bytes.
func (p *Publisher) settleVisible(ctx context.Context, at exportFolders, intent PublicationIntent) (ExportOutcome, error) {
	version, err := verifyPublishedRegularFile(at.scratch, intent.DestRel, intent.Bytes, intent.StagedIdentity, intent.SHA256)
	if errors.Is(err, ErrProvenanceMismatch) {
		return ExportOutcome{}, err
	}
	if err != nil {
		// The rename moved this very file. Without its version, its origin
		// counts and exact source mapping does not.
		warnExport(ctx, intent, "read back a saved result", err)
		version = FileVersion{EntryIdentity: intent.StagedIdentity}
	}
	receipt := buildReceipt(intent, version)
	intent.Receipt = &receipt
	return p.recordPublished(ctx, at, intent)
}

// recordPublished writes the origin record and the outcome of a visible file,
// and clears its intent once both are on disk.
func (p *Publisher) recordPublished(ctx context.Context, at exportFolders, intent PublicationIntent) (ExportOutcome, error) {
	outcome := NewExportSuccess(*intent.Receipt)
	outcome.ResponseBody = intent.ResponseBody
	originErr := p.recordOrigin(at, intent, intent.Receipt.FileVersion)
	var intentErr error
	if intent.State != intentPublished {
		intent.State = intentPublished
		intentErr = intent.write(at.meta)
	}
	p.reach("after_published_intent")
	outcomeErr := p.recordOutcome(ctx, intent, outcome)
	if originErr == nil && outcomeErr == nil {
		if err := intent.remove(at.meta); err != nil {
			warnExport(ctx, intent, "clear a settled export", err)
			return outcome, err
		}
		return outcome, nil
	}
	err := errors.Join(originErr, intentErr, outcomeErr)
	warnExport(ctx, intent, "record a saved result", err)
	return outcome, err
}

// recordOrigin binds the origin of a saved file to its path. A record another
// export left there stays only while its own file is still in place.
func (p *Publisher) recordOrigin(at exportFolders, intent PublicationIntent, version FileVersion) error {
	rec := buildOriginRecord(intent, version)
	if intent.Renamed {
		rec = joinOrigins([]OriginRecord{rec})
	}
	old, found, err := p.Provenance.Load(at.meta, intent.SessionID, intent.DestRel)
	if err != nil || !found {
		// An unreadable record says nothing worth keeping.
		return p.Provenance.Record(at.meta, rec)
	}
	if old.InvocationID == rec.InvocationID {
		return nil
	}
	if matches, _ := verifyFileMatchesIntent(at.scratch, intent.DestRel, intent); matches {
		return p.Provenance.Record(at.meta, rec)
	}
	current, err := inspectCommittedRecord(at.scratch, intent.DestRel, old, true)
	if err != nil || !current.Mutated {
		return err
	}
	return p.Provenance.Record(at.meta, joinOrigins([]OriginRecord{rec, old}))
}

// fail settles an export that saved nothing and returns its cause, joined with
// whatever kept the failure from being recorded in full.
func (p *Publisher) fail(ctx context.Context, at exportFolders, intent PublicationIntent, cause error, fallback func(error) string) error {
	body := ""
	if fallback != nil {
		body = fallback(cause)
	}
	_, err := p.settleFailed(ctx, at, intent.failed(cause, body))
	return errors.Join(cause, err)
}

func (i PublicationIntent) failed(cause error, body string) PublicationIntent {
	i.State = intentFailed
	i.FailureCode = ErrorCode(cause).String()
	i.FailureDetail = cause.Error()
	i.ResponseBody = body
	return i
}

// settleFailed records the failure first, so an interruption while cleaning up
// cannot turn it into a success, and then removes the staged file. Whatever
// could not be finished stays in the intent.
func (p *Publisher) settleFailed(ctx context.Context, at exportFolders, intent PublicationIntent) (ExportOutcome, error) {
	outcome := ExportOutcome{
		Destination:  intent.DisplayPath,
		ResponseBody: intent.ResponseBody,
		ErrorCode:    intent.FailureCode,
		ErrorDetail:  intent.FailureDetail,
	}
	err := p.recordOutcome(ctx, intent, outcome)
	p.reach("after_failed_outcome")
	switch cleanupErr := removeStagedFile(at.scratch, intent); {
	case errors.Is(cleanupErr, ErrProvenanceMismatch):
		// Another file is there now. It is not the export's to delete.
		warnExport(ctx, intent, "leave a changed staged file", cleanupErr)
	case cleanupErr != nil:
		err = errors.Join(err, fmt.Errorf("%w: %w", ErrCleanupFailed, cleanupErr))
	}
	if intent.Renamed {
		err = errors.Join(err, p.recordOrigin(at, intent, FileVersion{EntryIdentity: intent.StagedIdentity}))
	}
	if err == nil {
		err = intent.remove(at.meta)
	} else if writeErr := writeFailedIntent(at.meta, intent); writeErr != nil {
		err = errors.Join(err, fmt.Errorf("%w: keep failed export: %w", ErrOutcomePersistence, writeErr))
	}
	if err != nil {
		warnExport(ctx, intent, "settle a failed export", err)
	}
	return outcome, err
}

// writeFailedIntent keeps the failure even when the reply that goes with it
// does not fit in a record.
func writeFailedIntent(metaRoot string, intent PublicationIntent) error {
	err := intent.write(metaRoot)
	if errors.Is(err, errRecordOversize) {
		intent.ResponseBody = ""
		err = intent.write(metaRoot)
	}
	return err
}

// recordOutcome runs to its end when the caller stops: the outcome is decided.
func (p *Publisher) recordOutcome(ctx context.Context, intent PublicationIntent, outcome ExportOutcome) error {
	if p.Outcomes == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	err := p.Outcomes.RecordExportOutcome(ctx, intent.SessionID, intent.InvocationID, outcome)
	if errors.Is(err, errRecordOversize) && !outcome.Succeeded {
		outcome.ResponseBody = ""
		err = p.Outcomes.RecordExportOutcome(ctx, intent.SessionID, intent.InvocationID, outcome)
	}
	if err != nil && !errors.Is(err, ErrOutcomePersistence) {
		err = fmt.Errorf("%w: %w", ErrOutcomePersistence, err)
	}
	return err
}

func (p *Publisher) lookupOutcome(ctx context.Context, sessionID, invocationID string) (ExportOutcome, bool, error) {
	lookup, ok := p.Outcomes.(OutcomeLookup)
	if !ok {
		return ExportOutcome{}, false, nil
	}
	return lookup.LookupExportOutcome(context.WithoutCancel(ctx), sessionID, invocationID)
}

func warnExport(ctx context.Context, intent PublicationIntent, step string, err error) {
	slog.WarnContext(ctx, "scratch export: "+step, "session_id", intent.SessionID, "invocation_id", intent.InvocationID, "error", err)
}
