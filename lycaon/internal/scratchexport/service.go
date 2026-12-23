package scratchexport

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/scratch"
	"strings"
)

// ErrWriteNotAuthorized marks a save_as request denied by the current scratch-write posture
// (such as Ask mode, read-only posture, or missing scratch-write authority).
var ErrWriteNotAuthorized = errors.New("scratch export write is not authorized under current posture")

// ErrScratchUnavailable marks a save_as request in an invocation without an accessible session scratch folder.
var ErrScratchUnavailable = errors.New("session scratch is unavailable for export")

// WriteAuthorizer rechecks whether the current invocation may create a new
// regular file at dest inside session scratch under the active posture.
type WriteAuthorizer func(ctx context.Context, dest scratch.Destination) error

// ServiceRequest describes one tool-level save_as export routed through the
// authoritative scratch export service.
type ServiceRequest struct {
	SessionID              string
	InvocationID           string
	ScratchRoot            string
	HostMetaRoot           string
	Destination            string
	ConfiguredSpillCeiling int64
	ProducerLimit          int64
	Origin                 OriginInput
	AuthorizeWrite         WriteAuthorizer
	Frame                  func(effectiveCeiling int64) (FramedPayload, error)
	FormatResponse         func(receipt Receipt) (string, error)
	FallbackResponse       func(exportErr error) string
}

// Service provides authoritative preflight, write-door authorization,
// publication, custody inspection, and recovery for session scratch exports.
type Service struct {
	Publisher *Publisher
}

// NewService creates a scratch export service backed by quota and optional outcome recorder.
func NewService(quota Quota, outcomes OutcomeRecorder) *Service {
	return &Service{
		Publisher: &Publisher{
			Quota:    quota,
			Outcomes: outcomes,
		},
	}
}

// Preflight validates scratch availability, write-door authorization, and the
// live rooted destination BEFORE invoking any consuming/effectful producer.
func (s *Service) Preflight(ctx context.Context, scratchRoot, hostMetaRoot, rawDest string, authorize WriteAuthorizer) (scratch.Destination, error) {
	if s == nil || s.Publisher == nil {
		return scratch.Destination{}, ErrScratchUnavailable
	}
	scratchRoot = strings.TrimSpace(scratchRoot)
	hostMetaRoot = strings.TrimSpace(hostMetaRoot)
	if scratchRoot == "" {
		return scratch.Destination{}, ErrScratchUnavailable
	}
	if err := validateHostMetaRoot(hostMetaRoot, scratchRoot); err != nil {
		return scratch.Destination{}, err
	}
	dest, err := scratch.NormalizeDestination(rawDest)
	if err != nil {
		return scratch.Destination{}, err
	}
	// Fail closed when no write authorizer is provided.
	if authorize == nil {
		return scratch.Destination{}, fmt.Errorf("%w: scratch write authorizer is required", ErrWriteNotAuthorized)
	}
	if err := authorize(ctx, dest); err != nil {
		if errors.Is(err, ErrWriteNotAuthorized) {
			return scratch.Destination{}, err
		}
		return scratch.Destination{}, fmt.Errorf("%w: %w", ErrWriteNotAuthorized, err)
	}
	return PreflightDestination(scratchRoot, rawDest)
}

// LookupReplay checks whether (sessionID, invocationID) already has a recorded
// or recoverable export outcome AFTER enforcing scratch availability, meta-root
// validation, destination normalization, and write authorization. It never
// runs PreflightDestination or recreates a missing working copy on replay, and
// preserves the full recorded bounded ExportOutcome (including continuation,
// metadata, warnings, and post-consumption export failures).
func (s *Service) LookupReplay(
	ctx context.Context,
	sessionID, invocationID, scratchRoot, hostMetaRoot, rawDest string,
	authorize WriteAuthorizer,
) (scratch.Destination, ExportOutcome, bool, error) {
	if s == nil || s.Publisher == nil {
		return scratch.Destination{}, ExportOutcome{}, false, ErrScratchUnavailable
	}
	scratchRoot = strings.TrimSpace(scratchRoot)
	hostMetaRoot = strings.TrimSpace(hostMetaRoot)
	if scratchRoot == "" {
		return scratch.Destination{}, ExportOutcome{}, false, ErrScratchUnavailable
	}
	if err := validateHostMetaRoot(hostMetaRoot, scratchRoot); err != nil {
		return scratch.Destination{}, ExportOutcome{}, false, err
	}
	dest, err := scratch.NormalizeDestination(rawDest)
	if err != nil {
		return scratch.Destination{}, ExportOutcome{}, false, err
	}
	if authorize == nil {
		return scratch.Destination{}, ExportOutcome{}, false, fmt.Errorf("%w: scratch write authorizer is required", ErrWriteNotAuthorized)
	}
	if err := authorize(ctx, dest); err != nil {
		if errors.Is(err, ErrWriteNotAuthorized) {
			return scratch.Destination{}, ExportOutcome{}, false, err
		}
		return scratch.Destination{}, ExportOutcome{}, false, fmt.Errorf("%w: %w", ErrWriteNotAuthorized, err)
	}
	sessionID = strings.TrimSpace(sessionID)
	invocationID = strings.TrimSpace(invocationID)
	if sessionID == "" || invocationID == "" {
		return dest, ExportOutcome{}, false, nil
	}
	releaseSession := lockSessionShared(hostMetaRoot, sessionID)
	defer releaseSession()
	releaseOcc := lockOccurrence(hostMetaRoot, sessionID, invocationID)
	defer releaseOcc()
	if lookup, ok := s.Publisher.Outcomes.(OutcomeLookup); ok && lookup != nil {
		outcome, found, lookupErr := lookup.LookupExportOutcome(ctx, sessionID, invocationID)
		if lookupErr != nil {
			return dest, ExportOutcome{}, true, lookupErr
		}
		if found {
			return dest, outcome, true, nil
		}
	}
	intentRel, intent, foundIntent, intentErr := findIntentForOccurrence(hostMetaRoot, sessionID, invocationID)
	if intentErr != nil {
		return dest, ExportOutcome{}, true, intentErr
	}
	if !foundIntent {
		return dest, ExportOutcome{}, false, nil
	}
	var rep RecoveryReport
	settled, recErr := s.Publisher.recoverIntent(ctx, hostMetaRoot, scratchRoot, intentRel, intent, &rep)
	if recErr != nil {
		// If persistence failed during recovery but intent already holds a
		// settled bounded response, return it rather than re-running the producer.
		if settled != nil && strings.TrimSpace(settled.ResponseBody) != "" {
			out := ExportOutcome{
				Destination:  settled.DisplayPath,
				Succeeded:    settled.State == intentPublished,
				Receipt:      settled.Receipt,
				ResponseBody: settled.ResponseBody,
				ErrorCode:    settled.FailureCode,
				ErrorDetail:  settled.FailureDetail,
			}
			return dest, out, true, nil
		}
		return dest, ExportOutcome{}, true, recErr
	}
	if settled != nil && settled.Receipt != nil {
		out := NewExportSuccess(*settled.Receipt)
		out.ResponseBody = settled.ResponseBody
		return dest, out, true, nil
	}
	if settled != nil && settled.State == intentFailed {
		out := ExportOutcome{
			Destination:  settled.DisplayPath,
			Succeeded:    false,
			ResponseBody: settled.ResponseBody,
			ErrorCode:    settled.FailureCode,
			ErrorDetail:  settled.FailureDetail,
		}
		return dest, out, true, nil
	}
	return dest, ExportOutcome{}, true, fmt.Errorf("%w: occurrence reconciled without receipt", ErrRecordedExportFailed)
}

// RecordFinalResponse persists the final bounded operation response (saved
// envelope with continuation/metadata/warnings, or bounded inline fallback with
// export_error) alongside the occurrence so replay preserves full fidelity.
func (s *Service) RecordFinalResponse(ctx context.Context, sessionID, invocationID string, outcome ExportOutcome) error {
	if s == nil || s.Publisher == nil || s.Publisher.Outcomes == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	invocationID = strings.TrimSpace(invocationID)
	if sessionID == "" || invocationID == "" {
		return nil
	}
	return s.Publisher.Outcomes.RecordExportOutcome(ctx, sessionID, invocationID, outcome)
}

// RecordTerminalDenial delegates to Publisher.RecordTerminalDenial so an
// authorization denial remains durable even across SQLite persistence faults.
func (s *Service) RecordTerminalDenial(ctx context.Context, hostMetaRoot, sessionID, invocationID, destRel, responseBody string, cause error) error {
	if s == nil || s.Publisher == nil {
		return ErrScratchUnavailable
	}
	return s.Publisher.RecordTerminalDenial(ctx, hostMetaRoot, sessionID, invocationID, destRel, responseBody, cause)
}

// Publish rechecks write-door authorization and publishes the framed payload
// atomically with no-clobber semantics, custody binding, and quota accounting.
// Same-occurrence replay is handled inside Publisher.Publish before live
// destination-exists checks so an already-published occurrence replays cleanly.
func (s *Service) Publish(ctx context.Context, req ServiceRequest) (Receipt, error) {
	if s == nil || s.Publisher == nil {
		return Receipt{}, ErrScratchUnavailable
	}
	scratchRoot := strings.TrimSpace(req.ScratchRoot)
	hostMetaRoot := strings.TrimSpace(req.HostMetaRoot)
	if scratchRoot == "" {
		return Receipt{}, ErrScratchUnavailable
	}
	if err := validateHostMetaRoot(hostMetaRoot, scratchRoot); err != nil {
		return Receipt{}, err
	}
	dest, err := scratch.NormalizeDestination(req.Destination)
	if err != nil {
		return Receipt{}, err
	}
	if req.AuthorizeWrite == nil {
		return Receipt{}, fmt.Errorf("%w: scratch write authorizer is required", ErrWriteNotAuthorized)
	}
	if err := req.AuthorizeWrite(ctx, dest); err != nil {
		if errors.Is(err, ErrWriteNotAuthorized) {
			return Receipt{}, err
		}
		return Receipt{}, fmt.Errorf("%w: %w", ErrWriteNotAuthorized, err)
	}
	return s.Publisher.Publish(ctx, PublishRequest{
		SessionID:              req.SessionID,
		InvocationID:           req.InvocationID,
		ScratchRoot:            req.ScratchRoot,
		HostMetaRoot:           req.HostMetaRoot,
		Destination:            req.Destination,
		ConfiguredSpillCeiling: req.ConfiguredSpillCeiling,
		ProducerLimit:          req.ProducerLimit,
		Origin:                 req.Origin,
		Frame:                  req.Frame,
		FormatResponse:         req.FormatResponse,
		FallbackResponse:       req.FallbackResponse,
	})
}

// Inspect delegates to the host-authoritative provenance store.
func (s *Service) Inspect(hostMetaRoot, scratchRoot, sessionID, relPath string, verifyDigest bool) (CustodyAssessment, error) {
	if s == nil || s.Publisher == nil {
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
	if s == nil || s.Publisher == nil {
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

// Recover delegates to the publisher's serialized intent recovery.
func (s *Service) Recover(ctx context.Context, hostMetaRoot, scratchRoot, sessionID string) (RecoveryReport, error) {
	if s == nil || s.Publisher == nil {
		return RecoveryReport{}, ErrScratchUnavailable
	}
	return s.Publisher.Recover(ctx, hostMetaRoot, scratchRoot, sessionID)
}

// ForgetSession releases in-memory quota state for a deleted session.
func (s *Service) ForgetSession(sessionID string) {
	if s == nil || s.Publisher == nil || s.Publisher.Quota == nil {
		return
	}
	if forgetter, ok := s.Publisher.Quota.(interface{ ForgetSession(string) }); ok {
		forgetter.ForgetSession(strings.TrimSpace(sessionID))
	}
}
