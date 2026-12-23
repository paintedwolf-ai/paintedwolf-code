// Package scratchexport implements rooted, descriptor-safe, atomic no-clobber
// staging, boundary framing, quota enforcement, origin/custody binding, and
// intent-based crash recovery for saving tool results to session scratch.
package scratchexport

import (
	"errors"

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
	// ErrCleanupFailed marks a guarded staged temp cleanup failure where recovery evidence is preserved.
	ErrCleanupFailed = errors.New("scratch export staged temp cleanup failed")
)

// ErrorCode maps a scratch export error to a stable machine-readable code.
func ErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrWriteNotAuthorized):
		return "SCRATCH_EXPORT_WRITE_DENIED"
	case errors.Is(err, ErrScratchUnavailable):
		return "SCRATCH_EXPORT_UNAVAILABLE"
	case errors.Is(err, ErrHostMetaUnavailable):
		return "SCRATCH_EXPORT_HOST_META_UNAVAILABLE"
	case errors.Is(err, ErrReservedPath):
		return "SCRATCH_EXPORT_RESERVED_PATH"
	case errors.Is(err, ErrSymlinkComponent):
		return "SCRATCH_EXPORT_SYMLINK_REFUSED"
	case errors.Is(err, ErrParentMissing):
		return "SCRATCH_EXPORT_PARENT_MISSING"
	case errors.Is(err, ErrParentNotDirectory):
		return "SCRATCH_EXPORT_PARENT_NOT_DIRECTORY"
	case errors.Is(err, ErrHardLinkTarget):
		return "SCRATCH_EXPORT_HARD_LINK_REFUSED"
	case errors.Is(err, ErrNonRegularTarget):
		return "SCRATCH_EXPORT_NON_REGULAR_TARGET"
	case errors.Is(err, ErrDestinationExists):
		return "SCRATCH_EXPORT_DESTINATION_EXISTS"
	case errors.Is(err, ErrQuotaExceeded):
		return "SCRATCH_EXPORT_QUOTA_EXCEEDED"
	case errors.Is(err, ErrRecordTooLarge):
		return "SCRATCH_EXPORT_RECORD_TOO_LARGE"
	case errors.Is(err, ErrInvalidFormat):
		return "SCRATCH_EXPORT_INVALID_FORMAT"
	case errors.Is(err, ErrProvenanceMismatch):
		return "SCRATCH_EXPORT_PROVENANCE_MISMATCH"
	case errors.Is(err, ErrSessionMismatch):
		return "SCRATCH_EXPORT_SESSION_MISMATCH"
	case errors.Is(err, ErrOutcomePersistence):
		return "SCRATCH_EXPORT_OUTCOME_PERSISTENCE_FAILED"
	case errors.Is(err, ErrRecordedExportFailed):
		return "SCRATCH_EXPORT_RECORDED_FAILURE"
	case errors.Is(err, ErrCleanupFailed):
		return "SCRATCH_EXPORT_CLEANUP_FAILED"
	case errors.Is(err, ErrInvalidDestination):
		return "SCRATCH_EXPORT_INVALID_DESTINATION"
	default:
		return "SCRATCH_EXPORT_FAILED"
	}
}
