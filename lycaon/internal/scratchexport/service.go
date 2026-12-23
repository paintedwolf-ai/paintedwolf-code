package scratchexport

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/scratch"
)

// WriteAuthorizer rechecks whether the current invocation may create a new
// regular file at dest inside session scratch under the active posture.
type WriteAuthorizer func(ctx context.Context, dest scratch.Destination) error

// RecoveryAuthorizer is WriteAuthorizer for a call whose turn is over: surfaceID
// is the coordinator surface the call was made on.
type RecoveryAuthorizer func(ctx context.Context, surfaceID string, dest scratch.Destination) error

// ServiceRequest describes one result to save as a new file.
type ServiceRequest struct {
	SessionID    string
	InvocationID string
	// SurfaceID is the coordinator surface of the call, so that a recovery can
	// ask for permission as the call did.
	SurfaceID   string
	ScratchRoot string
	// HostMetaRoot holds the export's records, outside the scratch folder.
	HostMetaRoot           string
	Destination            string
	ConfiguredSpillCeiling int64
	ProducerLimit          int64
	Origin                 OriginInput
	// AuthorizeWrite is asked before the result is staged and again right
	// before its file becomes visible.
	AuthorizeWrite WriteAuthorizer
	// Frame returns as much of the result as fits in effectiveCeiling bytes. It
	// runs while the scratch folder is held and must not save another export.
	Frame func(effectiveCeiling int64) (FramedPayload, error)
	// FormatResponse renders the reply for a saved result.
	FormatResponse func(receipt Receipt) (string, error)
	// FallbackResponse renders the reply for a result that was not saved.
	FallbackResponse func(exportErr error) string
}

// Service is the save_as entry point for tools: preflight, publication, origin
// inspection, and recovery.
type Service struct {
	Publisher *Publisher
}

// NewService creates a scratch export service bounded by quota.
func NewService(quota *SessionQuota, outcomes OutcomeRecorder) *Service {
	return &Service{Publisher: &Publisher{Quota: quota, Outcomes: outcomes}}
}

func (s *Service) available() bool { return s != nil && s.Publisher != nil }

// Preflight checks scratch availability, permission, and the destination
// before a tool produces anything.
func (s *Service) Preflight(ctx context.Context, scratchRoot, hostMetaRoot, rawDest string, authorize WriteAuthorizer) (scratch.Destination, error) {
	if !s.available() {
		return scratch.Destination{}, ErrScratchUnavailable
	}
	at, err := newExportFolders(scratchRoot, hostMetaRoot)
	if err != nil {
		return scratch.Destination{}, err
	}
	return admitDestination(ctx, at.scratch, rawDest, authorize)
}

// LookupReplay returns the recorded outcome of an invocation that already
// exported, so it is answered without running its tool again.
func (s *Service) LookupReplay(
	ctx context.Context,
	sessionID, invocationID, scratchRoot, hostMetaRoot, rawDest string,
	authorize WriteAuthorizer,
) (scratch.Destination, ExportOutcome, bool, error) {
	if !s.available() {
		return scratch.Destination{}, ExportOutcome{}, false, ErrScratchUnavailable
	}
	at, err := newExportFolders(scratchRoot, hostMetaRoot)
	if err != nil {
		return scratch.Destination{}, ExportOutcome{}, false, err
	}
	dest, err := authorizeDestination(ctx, rawDest, authorize)
	if err != nil {
		return scratch.Destination{}, ExportOutcome{}, false, err
	}
	sessionID, invocationID = strings.TrimSpace(sessionID), strings.TrimSpace(invocationID)
	if sessionID == "" || invocationID == "" {
		return dest, ExportOutcome{}, false, nil
	}
	unlock, err := lockFolder(ctx, at.scratch)
	if err != nil {
		return dest, ExportOutcome{}, false, err
	}
	defer unlock()
	outcome, settled, err := s.Publisher.settleRecorded(ctx, at, sessionID, invocationID, authorize)
	if settled {
		// What could not be recorded is logged and stays in the intent.
		return dest, outcome, true, nil
	}
	return dest, ExportOutcome{}, false, err
}

// Refuse settles an export that a tool cannot make, for cause, and returns the
// outcome that stands. An export that already happened stays saved.
func (s *Service) Refuse(ctx context.Context, req ServiceRequest, cause error) (ExportOutcome, error) {
	if !s.available() {
		return ExportOutcome{}, ErrScratchUnavailable
	}
	at, intent, err := beginExport(req)
	if err != nil {
		return ExportOutcome{}, err
	}
	unlock, err := lockFolder(ctx, at.scratch)
	if err != nil {
		return ExportOutcome{}, err
	}
	defer unlock()
	refuse := func(context.Context, scratch.Destination) error { return cause }
	outcome, settled, err := s.Publisher.settleRecorded(ctx, at, intent.SessionID, intent.InvocationID, refuse)
	if settled {
		return outcome, nil
	}
	if err != nil {
		return ExportOutcome{}, err
	}
	body := ""
	if req.FallbackResponse != nil {
		body = req.FallbackResponse(cause)
	}
	outcome, _ = s.Publisher.settleFailed(ctx, at, intent.failed(cause, body))
	return outcome, nil
}

// Publish saves the framed result as a new file, once per invocation.
func (s *Service) Publish(ctx context.Context, req ServiceRequest) (Receipt, error) {
	if !s.available() {
		return Receipt{}, ErrScratchUnavailable
	}
	return s.Publisher.Publish(ctx, req)
}

// Inspect delegates to the host-authoritative provenance store.
func (s *Service) Inspect(hostMetaRoot, scratchRoot, sessionID, relPath string, verifyDigest bool) (CustodyAssessment, error) {
	if !s.available() {
		return CustodyAssessment{}, ErrScratchUnavailable
	}
	return s.Publisher.Provenance.Inspect(hostMetaRoot, scratchRoot, sessionID, relPath, verifyDigest)
}

// RecordDerivedCopy binds host-authoritative provenance for a scratch file
// produced by an observable file copy or move from src. Exact evidence mapping
// is preserved only when exactCopy is true and the destination matches src's
// digest and byte length; otherwise DeriveFromCopy downgrades to conservative
// custody while preserving external/mixed classification.
func (s *Service) RecordDerivedCopy(hostMetaRoot, scratchRoot string, src OriginRecord, destRel string, exactCopy bool) (OriginRecord, error) {
	if !s.available() {
		return OriginRecord{}, ErrScratchUnavailable
	}
	if err := validateHostMetaRoot(hostMetaRoot, scratchRoot); err != nil {
		return OriginRecord{}, err
	}
	dest, err := scratch.NormalizeDestination(destRel)
	if err != nil {
		return OriginRecord{}, err
	}
	ver, sha, size, err := InspectFileVersionAndDigest(scratchRoot, dest.RelPath)
	if err != nil {
		return OriginRecord{}, err
	}
	derived := DeriveFromCopy(src, dest.RelPath, exactCopy, ver, sha, size)
	if err := s.Publisher.Provenance.Record(hostMetaRoot, derived); err != nil {
		return OriginRecord{}, err
	}
	return derived, nil
}

// Recover settles the exports of sessionID that a stop of the host left
// unfinished.
func (s *Service) Recover(ctx context.Context, hostMetaRoot, scratchRoot, sessionID string, authorize RecoveryAuthorizer) error {
	if !s.available() {
		return ErrScratchUnavailable
	}
	return s.Publisher.Recover(ctx, hostMetaRoot, scratchRoot, sessionID, authorize)
}
