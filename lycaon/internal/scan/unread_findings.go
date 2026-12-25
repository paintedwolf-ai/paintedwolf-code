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

// A finding whose file a generation could not read was not checked: the scan
// neither reports it nor shows that it is gone. It stays, and says so.

// sourceView answers which findings one generation of a project could not check.
type sourceView struct {
	root string
	gaps sourcesnapshot.Gaps
}

func readSourceView(ctx context.Context, q *db.Queries, canonicalPath, snapshotID string) (sourceView, error) {
	gaps, err := sourcesnapshot.ReadGaps(ctx, q, snapshotID)
	return sourceView{root: filepath.Clean(canonicalPath), gaps: gaps}, err
}

func (v sourceView) unread(finding api.SecurityFinding) *api.FindingUnread {
	if len(v.gaps) == 0 {
		return nil
	}
	var out *api.FindingUnread
	scanfindings.VisitFindingLocations(&finding, func(location *api.SecurityFindingLocation) {
		if boundary, unread := v.gaps.Unread(v.root, findingFile(location)); unread && out == nil {
			out = &api.FindingUnread{Path: boundary.Path, Reason: api.SourceWindowBoundaryReason(boundary.Reason)}
		}
	})
	return out
}

func findingFile(location *api.SecurityFindingLocation) string {
	return strings.Trim(filepath.ToSlash(location.URI), "/")
}

// withUnread adds the project's present findings this scan could not check and
// marks each finding for the scan's own generation.
func withUnread(ctx context.Context, q *db.Queries, scan *api.CodeScan, findings []api.SecurityFinding) ([]api.SecurityFinding, error) {
	view, err := readSourceView(ctx, q, scan.CanonicalPath, scan.SourceSnapshotID)
	if err != nil {
		return nil, err
	}
	if len(view.gaps) > 0 {
		present, err := presentFindings(ctx, q, scan.CanonicalPath, scan.ScannerID)
		if err != nil {
			return nil, err
		}
		for _, finding := range findings {
			delete(present, FindingIdentity(finding))
		}
		for _, finding := range present {
			if view.unread(finding) != nil {
				findings = append(findings, finding)
			}
		}
	}
	for i := range findings {
		findings[i].Unread = view.unread(findings[i])
	}
	return findings, nil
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
	reopened := (sourcesnapshot.Snapshot{Boundaries: generation.Reopened}).Gaps()
	root := filepath.Clean(row.CanonicalPath)
	files := make(map[string]bool)
	for _, finding := range present {
		scanfindings.VisitFindingLocations(&finding, func(location *api.SecurityFindingLocation) {
			file := findingFile(location)
			if _, found := reopened.Over(root, file); found {
				files[file] = true
			}
		})
	}
	var gone []string
	current := generation.Snapshot.Gaps()
	for file := range files {
		if _, unread := current.Unread(root, file); unread {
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
	return UniqueSortedStrings(gone), nil
}
