package scan

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// FolderRootIDs names scanned folders by the project root they are.
type FolderRootIDs map[string]string

// For returns the root ID of the folder at canonicalPath, or the path itself
// for a folder no pass recorded.
func (ids FolderRootIDs) For(canonicalPath string) string {
	path := strings.TrimSpace(canonicalPath)
	if id := strings.TrimSpace(ids[path]); id != "" {
		return id
	}
	return path
}

func (ids FolderRootIDs) add(roots []RequiredRoot) {
	for _, root := range roots {
		path := strings.TrimSpace(root.CanonicalPath)
		if _, known := ids[path]; path != "" && !known {
			ids[path] = root.Name()
		}
	}
}

// Name is the root's ID, or its path when the pass recorded none.
func (r RequiredRoot) Name() string {
	if name := strings.TrimSpace(r.RootID); name != "" {
		return name
	}
	return strings.TrimSpace(r.CanonicalPath)
}

// RequiredRootIDs names the folders of one pass's required roots.
func RequiredRootIDs(roots []RequiredRoot) FolderRootIDs {
	ids := make(FolderRootIDs, len(roots))
	ids.add(roots)
	return ids
}

// ScanFolderRootIDs names the folders of scans from the passes they belong to.
func ScanFolderRootIDs(ctx context.Context, passes *FullPassStore, records []*api.CodeScan) (FolderRootIDs, error) {
	ids := make(FolderRootIDs, len(records))
	if passes == nil {
		return ids, nil
	}
	checkedPass := make(map[string]bool)
	loadPass := func(passID string) error {
		passID = strings.TrimSpace(passID)
		if passID == "" || checkedPass[passID] {
			return nil
		}
		checkedPass[passID] = true
		roots, ok, err := passes.RequiredRootsForPass(ctx, passID)
		if err != nil || !ok {
			return err
		}
		ids.add(roots)
		return nil
	}
	named := func(rec *api.CodeScan) bool {
		_, ok := ids[strings.TrimSpace(rec.CanonicalPath)]
		return ok
	}
	for _, rec := range records {
		if rec == nil || named(rec) {
			continue
		}
		if err := loadPass(rec.AssessmentID); err != nil {
			return nil, err
		}
		if named(rec) {
			continue
		}
		passIDs, err := passes.PassIDsForScan(ctx, rec.ID)
		if err != nil {
			return nil, err
		}
		for _, id := range passIDs {
			if err := loadPass(id); err != nil {
				return nil, err
			}
		}
	}
	return ids, nil
}
