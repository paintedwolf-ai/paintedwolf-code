package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// ErrAmbiguousScanID is returned when a short scan id prefix matches more than
// one stored scan.
var ErrAmbiguousScanID = errors.New("ambiguous short scan id prefix matches multiple scans")

// ResolveProjectScanID expands a full UUID or unambiguous short id prefix to the
// stored scan id across the project's folders. Empty input or absent scans
// return ("", nil); ambiguous short prefixes return ErrAmbiguousScanID unless
// an exact full UUID match exists in one of the folders.
func ResolveProjectScanID(ctx context.Context, coord ScanCoordinator, projectDirs []string, scanID string) (string, error) {
	if coord == nil {
		return "", fmt.Errorf("scan coordinator not configured")
	}
	scanID = strings.TrimSpace(scanID)
	if scanID == "" {
		return "", nil
	}
	if len(scanID) < 8 || len(scanID) > 36 {
		return "", nil
	}
	canonicals, err := canonicalUniquePaths(projectDirs)
	if err != nil {
		return "", err
	}
	var match string
	var ambiguousErr error
	for _, canonical := range canonicals {
		id, err := coord.ResolveID(ctx, canonical, scanID)
		if err != nil {
			if errors.Is(err, ErrAmbiguousScanID) {
				if ambiguousErr == nil {
					ambiguousErr = err
				}
				continue
			}
			return "", err
		}
		if id == "" {
			continue
		}
		if id == scanID {
			return id, nil
		}
		if match != "" && match != id {
			if ambiguousErr == nil {
				ambiguousErr = fmt.Errorf("%w: %q", ErrAmbiguousScanID, scanID)
			}
			continue
		}
		match = id
	}
	if ambiguousErr != nil {
		return "", ambiguousErr
	}
	return match, nil
}

// ResolveID finds at most two indexed ids without loading scan evidence.
// It returns (id, nil) on a single or exact match, ("", nil) when absent, and
// ("", ErrAmbiguousScanID) when a short prefix matches multiple scans.
func (c *CoordinatorImpl) ResolveID(ctx context.Context, canonicalPath, prefix string) (string, error) {
	if c == nil || c.reads == nil {
		return "", nil
	}
	ids, err := c.reads.tx.queries.ResolveCodeScanIDsByPrefix(ctx, db.ResolveCodeScanIDsByPrefixParams{
		CanonicalPath: canonicalPath,
		Prefix:        prefix,
		PrefixEnd:     prefix + "~",
	})
	if err != nil {
		return "", err
	}
	var match string
	for _, id := range ids {
		if id == prefix {
			return id, nil
		}
		if match != "" {
			return "", fmt.Errorf("%w: %q", ErrAmbiguousScanID, prefix)
		}
		match = id
	}
	return match, nil
}
