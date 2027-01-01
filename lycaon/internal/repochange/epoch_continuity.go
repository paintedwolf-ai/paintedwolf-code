package repochange

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// ContiguousAfter reports whether ev covers every generation after prior without a gap.
func (ev Event) ContiguousAfter(prior Epoch) bool {
	if prior.BootID == "" || ev.EpochBootID != prior.BootID || ev.WorktreeEpoch <= prior.Value {
		return false
	}
	first := ev.FirstWorktreeEpoch
	if first == 0 || first > ev.WorktreeEpoch {
		first = ev.WorktreeEpoch
	}
	return first == prior.Value+1
}

func normalizeDebouncedChanges(projectDir, key string, changes []WorktreeChange, source Source) []WorktreeChange {
	normalized := make([]WorktreeChange, 0, len(changes))
	for _, change := range changes {
		path := normalizePathForRoot(key, change.Path)
		if path == "" {
			continue
		}
		if source == SourceWatcher && path != "." && privateWatcherNotice(projectDir, path) {
			continue
		}
		normalized = append(normalized, WorktreeChange{Path: path, Kind: change.Kind, Source: source})
	}
	return normalized
}

func canonicalDir(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	return filepath.Clean(abs)
}

// PhysicalRoot is the key under which the changes of root are counted: its folder
// with links resolved.
func PhysicalRoot(root string) string { return physicalDir(root) }

func physicalDir(root string) string {
	return fspath.CanonicalPath(canonicalDir(root))
}
