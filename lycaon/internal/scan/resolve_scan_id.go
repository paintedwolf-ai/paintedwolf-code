package scan

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// ResolveProjectScanID expands a full UUID or unambiguous short id prefix to the
// stored scan id across the project's folders. Empty input returns ("", nil).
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
	for _, canonical := range canonicals {
		id, err := coord.ResolveID(ctx, canonical, scanID)
		if err != nil {
			return "", err
		}
		if id == "" {
			continue
		}
		if id == scanID {
			return id, nil
		}
		if match != "" && match != id {
			return "", nil
		}
		match = id
	}
	return match, nil
}

// ResolveID finds at most two indexed ids without loading scan evidence.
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
			return "", nil
		}
		match = id
	}
	return match, nil
}
