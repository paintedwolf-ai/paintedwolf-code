package confine

import (
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Grants returns filesystem-path recovery grants (D22): the refused paths
// themselves, deduplicated by containment, marked as folders when the refused
// operation was on a folder. Credential-store access uses its separate
// capability rather than an ordinary path grant. Read metadata refusals on
// ancestor directories are satisfied by granting a refused descendant, and
// directory grants cover descendants only within the same floor layer.
func (s SandboxRefusals) Grants(access FilesystemAccess) []string {
	paths := s.Paths(access)
	candidates := make([]BoundaryPath, 0, len(paths))
	for i, path := range paths {
		if path.Grant == "" || path.Layer == FloorReadCredentialStore {
			continue
		}
		if access == AccessRead && metadataOnly(path.Operations) && hasGrantableDescendant(paths, i) {
			continue
		}
		candidates = append(candidates, path)
	}
	out := make([]string, 0, len(candidates))
	for i, candidate := range candidates {
		covered := false
		for j, other := range candidates {
			if i == j || other.Layer != candidate.Layer || fspath.PathEqual(other.Grant, candidate.Grant) {
				continue
			}
			if (other.Folder || isDir(other.Grant)) && fspath.PathAtOrUnder(candidate.Grant, other.Grant) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		grant := candidate.Grant
		if candidate.Folder && !strings.HasSuffix(grant, "/") {
			grant += "/"
		}
		if !slices.Contains(out, grant) {
			out = append(out, grant)
		}
	}
	return out
}

func metadataOnly(operations []string) bool {
	if len(operations) == 0 {
		return false
	}
	for _, op := range operations {
		if op != "file-read-metadata" {
			return false
		}
	}
	return true
}

func hasGrantableDescendant(paths []BoundaryPath, index int) bool {
	ancestor := paths[index].Path
	for i, other := range paths {
		if i != index && other.Grant != "" && fspath.PathStrictlyUnder(other.Path, ancestor) {
			return true
		}
	}
	return false
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
