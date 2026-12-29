package sourcerelations

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

// recentVersionsQuery lists versions a source_diff read can name.
const recentVersionsQuery = "SELECT path, version_id, parent_version_id FROM source_changes ORDER BY seq DESC LIMIT 20"

// VersionError refuses a version a read named by its id. Another version is
// never compared in its place.
type VersionError struct {
	Path, Version string
	// Lost is true for a recorded version whose text is not kept.
	Lost bool
}

var _ recordrelations.CodedError = (*VersionError)(nil)

func versionError(relPath, version string, err error) *VersionError {
	return &VersionError{Path: relPath, Version: version, Lost: errors.Is(err, sourceledger.ErrVersionUnavailable)}
}

func (e *VersionError) Error() string {
	return fmt.Sprintf("version %s of %s cannot be read", e.Version, e.Path)
}

// RejectCode is the code the refused read carries.
func (e *VersionError) RejectCode() policycode.Code {
	return policycode.CommandRecordsVersionUnreadable
}

// RejectData names the version, why it cannot be read, and the query that
// lists the versions that can.
func (e *VersionError) RejectData() map[string]any {
	return map[string]any{
		"path":                 e.Path,
		"records_version":      e.Version,
		"records_version_lost": e.Lost,
		"database_relation":    string(recordrelations.SourceChanges),
		"records_example":      recentVersionsQuery,
	}
}
