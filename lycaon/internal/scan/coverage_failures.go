package scan

import (
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// WithReplacements adds the scans that answer for replaced ones, over several
// steps, where the list lacks them. find returns nil for a scan it cannot see.
func WithReplacements(scans []api.CodeScan, find func(scanID string) (*api.CodeScan, error)) ([]api.CodeScan, error) {
	out := slices.Clone(scans)
	for i := 0; i < len(out); i++ {
		id := out[i].ReplacementScanID
		if id == "" || indexScan(out, id) >= 0 {
			continue
		}
		replacement, err := find(id)
		if err != nil {
			return nil, err
		}
		if replacement != nil {
			out = append(out, *replacement)
		}
	}
	return out, nil
}

func indexScan(scans []api.CodeScan, id string) int {
	return slices.IndexFunc(scans, func(s api.CodeScan) bool { return s.ID == id })
}

// replacementAnswers reports that s was replaced and that the scan which now
// answers for it is among scans.
func replacementAnswers(s api.CodeScan, scans []api.CodeScan) bool {
	if s.ReplacementScanID == "" {
		return false
	}
	seen := map[string]bool{s.ID: true}
	for s.ReplacementScanID != "" {
		i := indexScan(scans, s.ReplacementScanID)
		if i < 0 || seen[scans[i].ID] {
			return false
		}
		s = scans[i]
		seen[s.ID] = true
	}
	return true
}

// laterScanForSameTarget reports whether later is a newer scan of the same
// (folder, scanner) pair as earlier.
func laterScanForSameTarget(earlier, later api.CodeScan) bool {
	return later.ScannerID == earlier.ScannerID &&
		later.CanonicalPath == earlier.CanonicalPath &&
		later.CreatedAt.After(earlier.CreatedAt)
}

// UnrecoveredScans retains unsuccessful work until a later completed execution
// of the same scanner on the same folder covers its target. A delta cannot
// replace a full pass. A replaced scan owes nothing itself: the scan that
// answers for it does.
func UnrecoveredScans(scans []api.CodeScan) []api.CodeScan {
	var out []api.CodeScan
	for _, failed := range scans {
		if failed.Status == api.CodeScanStatusComplete || replacementAnswers(failed, scans) {
			continue
		}
		recovered := false
		for _, later := range scans {
			if later.Status != api.CodeScanStatusComplete || !laterScanForSameTarget(failed, later) {
				continue
			}
			if later.TargetKind != api.ScanTargetPaths {
				recovered = true
				break
			}
			if failed.TargetKind != api.ScanTargetPaths || len(failed.TargetPaths) == 0 {
				continue
			}
			covered := true
			for _, path := range failed.TargetPaths {
				covered = covered && containsPath(later.TargetPaths, path)
			}
			if covered {
				recovered = true
				break
			}
		}
		if !recovered {
			out = append(out, failed)
		}
	}
	return out
}
