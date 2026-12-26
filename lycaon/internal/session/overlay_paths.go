package session

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
)

// FilterOverlayPromoteCandidatePathsForRoots drops engine-internal paths across roots.
func FilterOverlayPromoteCandidatePathsForRoots(roots []projectroot.RootRef, paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		_, rel, ok := projectroot.ParseBaselinePath(roots, p)
		if !ok {
			if _, primaryErr := projectroot.PrimaryRoot(roots); primaryErr == nil || strings.HasPrefix(p, "@") {
				continue
			}
			// Degenerate root sets without a primary keep bare rel paths so
			// baseline comparisons still run.
			rel = filepath.ToSlash(filepath.Clean(p))
		}
		if rel == "" || rel == "." {
			continue
		}
		if promotionstate.OmitOverlayPromotePath(rel) {
			continue
		}
		out = append(out, p)
	}
	return out
}
