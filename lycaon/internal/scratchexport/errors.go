// Package scratchexport saves tool results as new files in session scratch.
//
// One export at a time holds a scratch folder. Its commit point is the rename
// that makes the file visible: until then a stop or an error leaves no file and
// is recorded as a failure; from then on the export has happened and the rest
// runs to its end. An intent on disk carries an interrupted export across a
// restart.
package scratchexport

import (
	"errors"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
)

var (
	// ErrInvalidDestination marks a lexically invalid save_as path.
	ErrInvalidDestination = scratch.ErrInvalidDestination
	// ErrHostMetaUnavailable marks a missing host-owned metadata root outside writable scratch.
	ErrHostMetaUnavailable = errors.New("host-owned scratch export metadata root is unavailable")
	// ErrReservedPath marks a destination inside a host-reserved scratch area.
	ErrReservedPath = scratch.ErrReservedPath
	// ErrSymlinkComponent marks a symlink along the destination parent or leaf.
	ErrSymlinkComponent = errors.New("symlink component in scratch export destination")
	// ErrParentMissing marks a destination whose parent directory does not exist in scratch.
	ErrParentMissing = errors.New("scratch export parent directory does not exist")
	// ErrParentNotDirectory marks a destination whose parent entry is not a directory.
	ErrParentNotDirectory = errors.New("scratch export parent is not a directory")
	// ErrDestinationExists marks a destination already occupied by another entry.
	ErrDestinationExists = errors.New("scratch export destination already exists")
	// ErrNonRegularTarget marks a destination occupied by a directory, FIFO, device, or socket.
	ErrNonRegularTarget = errors.New("scratch export destination is not a regular file target")
	// ErrHardLinkTarget marks a destination occupied by a multi-link hard-link alias.
	ErrHardLinkTarget = errors.New("scratch export destination is a hard-link alias")
	// ErrQuotaExceeded marks an export that cannot fit within the effective byte ceiling or quota.
	ErrQuotaExceeded = errors.New("scratch export quota exceeded")
	// ErrRecordTooLarge marks a single mandatory record or envelope that cannot fit within the ceiling.
	ErrRecordTooLarge = errors.New("mandatory export record exceeds byte ceiling")
	// ErrInvalidFormat marks an unsupported export format or invalid structured payload.
	ErrInvalidFormat = errors.New("invalid scratch export format")
	// ErrProvenanceMismatch marks a published file whose identity or digest disagrees with its intent.
	ErrProvenanceMismatch = errors.New("scratch export provenance mismatch")
	// ErrSessionMismatch marks an attempt to inspect or recover another session's export metadata.
	ErrSessionMismatch = errors.New("scratch export session mismatch")
	// ErrOutcomePersistence marks a failure to durably record the export outcome while keeping recovery intent intact.
	ErrOutcomePersistence = errors.New("scratch export outcome persistence failed")
	// ErrRecordedExportFailed marks a replay of an occurrence whose prior export failed.
	ErrRecordedExportFailed = errors.New("recorded scratch export failed")
	// ErrCleanupFailed marks a staged file that could not be removed after its export failed.
	ErrCleanupFailed = errors.New("scratch export staged temp cleanup failed")
	// ErrWriteNotAuthorized marks a save_as request the session may not write to scratch.
	ErrWriteNotAuthorized = errors.New("scratch export write is not authorized under current posture")
	// ErrAuthorityUnavailable marks a permission check the host could not make. It
	// decides nothing: the export stays open and is asked about again.
	ErrAuthorityUnavailable = errors.New("whether the session may write to scratch could not be read")
	// ErrScratchUnavailable marks a save_as request in a call without a session scratch folder.
	ErrScratchUnavailable = errors.New("session scratch is unavailable for export")
	// ErrOperationUnfinished marks a call that ended before it had a result to save.
	ErrOperationUnfinished = errors.New("the operation ended before it had a result to save")
	// ErrInterrupted marks an export the host stopped before its file was ready.
	ErrInterrupted = errors.New("scratch export was interrupted before its file was ready")
)

// ErrorCode maps a scratch export error to its policy code.
func ErrorCode(err error) policycode.Code {
	switch {
	case err == nil:
		return policycode.Code{}
	case errors.Is(err, ErrWriteNotAuthorized):
		return policycode.ScratchExportWriteDenied
	case errors.Is(err, ErrOperationUnfinished):
		return policycode.ScratchExportOperationUnfinished
	case errors.Is(err, ErrScratchUnavailable):
		return policycode.ScratchExportUnavailable
	case errors.Is(err, ErrHostMetaUnavailable):
		return policycode.ScratchExportHostMetaUnavailable
	case errors.Is(err, ErrReservedPath):
		return policycode.ScratchExportReservedPath
	case errors.Is(err, ErrSymlinkComponent):
		return policycode.ScratchExportSymlinkRefused
	case errors.Is(err, ErrParentMissing):
		return policycode.ScratchExportParentMissing
	case errors.Is(err, ErrParentNotDirectory):
		return policycode.ScratchExportParentNotDirectory
	case errors.Is(err, ErrHardLinkTarget):
		return policycode.ScratchExportHardLinkRefused
	case errors.Is(err, ErrNonRegularTarget):
		return policycode.ScratchExportNonRegularTarget
	case errors.Is(err, ErrDestinationExists):
		return policycode.ScratchExportDestinationExists
	case errors.Is(err, ErrQuotaExceeded):
		return policycode.ScratchExportQuotaExceeded
	case errors.Is(err, ErrRecordTooLarge):
		return policycode.ScratchExportRecordTooLarge
	case errors.Is(err, ErrInvalidFormat):
		return policycode.ScratchExportInvalidFormat
	case errors.Is(err, ErrProvenanceMismatch):
		return policycode.ScratchExportProvenanceMismatch
	case errors.Is(err, ErrSessionMismatch):
		return policycode.ScratchExportSessionMismatch
	case errors.Is(err, ErrOutcomePersistence):
		return policycode.ScratchExportOutcomePersistenceFailed
	case errors.Is(err, ErrRecordedExportFailed):
		return policycode.ScratchExportRecordedFailure
	case errors.Is(err, ErrCleanupFailed):
		return policycode.ScratchExportCleanupFailed
	case errors.Is(err, ErrInvalidDestination):
		return policycode.ScratchExportInvalidDestination
	default:
		return policycode.ScratchExportFailed
	}
}
