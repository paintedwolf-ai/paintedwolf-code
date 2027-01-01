package scan

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// withUnread adds the project's present findings whose file the scan's source
// generation could not read. The scan neither reports them nor shows that they
// are gone.
func withUnread(ctx context.Context, q *db.Queries, scan *api.CodeScan, findings []api.SecurityFinding) ([]api.SecurityFinding, error) {
	gaps, err := sourcesnapshot.ReadGaps(ctx, q, scan.SourceSnapshotID)
	if err != nil || len(gaps) == 0 {
		return findings, err
	}
	present, err := presentFindings(ctx, q, scan.CanonicalPath, scan.ScannerID)
	if err != nil {
		return nil, err
	}
	for _, finding := range findings {
		delete(present, FindingIdentity(finding))
	}
	for _, finding := range present {
		if len(unreadFiles(gaps, scan.CanonicalPath, finding)) > 0 {
			findings = append(findings, finding)
		}
	}
	return findings, nil
}

// unreadFiles lists the finding's files that the gaps leave unknown.
func unreadFiles(gaps sourcesnapshot.Gaps, canonicalPath string, finding api.SecurityFinding) []string {
	root := filepath.Clean(canonicalPath)
	var files []string
	scanfindings.VisitFindingLocations(&finding, func(location *api.SecurityFindingLocation) {
		if file := strings.Trim(filepath.ToSlash(location.URI), "/"); gaps.Unread(root, file) {
			files = append(files, file)
		}
	})
	return files
}

// GoneWhileUnread names the files that left while the scanner's last generation
// could not look at them. Only its findings still remember them.
func (s *FindingStore) GoneWhileUnread(ctx context.Context, snapshots *sourcesnapshot.Store, row SeriesRow, generation SourceGeneration) ([]string, error) {
	if len(generation.Reopened) == 0 {
		return nil, nil
	}
	present, err := s.OpenFindings(ctx, row.CanonicalPath, row.ScannerID)
	if err != nil {
		return nil, err
	}
	reopened := sourcesnapshot.GapsOf(generation.Reopened)
	var files []string
	for _, finding := range present {
		files = append(files, unreadFiles(reopened, row.CanonicalPath, finding)...)
	}
	root := filepath.Clean(row.CanonicalPath)
	current := generation.Snapshot.Gaps()
	var gone []string
	for _, file := range UniqueSortedStrings(files) {
		if current.Unread(root, file) {
			continue
		}
		found, err := snapshots.HasPath(ctx, generation.Snapshot.ID, root, file)
		if err != nil {
			return nil, err
		}
		if !found {
			gone = append(gone, file)
		}
	}
	return gone, nil
}
