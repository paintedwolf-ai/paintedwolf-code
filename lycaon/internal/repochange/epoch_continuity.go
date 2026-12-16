package repochange

import (
	"github.com/lycaon/lycaon/internal/fspath"
	"path/filepath"
	"strings"
)

// EpochProbe binds a previously resolved root to its in-memory epoch counter.
// Capturing a probe resolves the physical path. Trying it never resolves paths
// or waits on a publisher. It cannot authorize reads or establish watch health.
type EpochProbe struct{ physical string }

// CaptureEpoch records the identity used by CurrentEpoch for a background open.
func CaptureEpoch(root string) (Epoch, EpochProbe) {
	key := physicalDir(root)
	return CurrentEpochByKey(key), EpochProbe{physical: key}
}

// TryEpochSnapshot reads the counter only. Matching values do not establish
// watch coverage. Missing keys and publications in progress have no snapshot.
func TryEpochSnapshot(p EpochProbe) (Epoch, bool) {
	if p.physical == "" || !epochMu.TryLock() {
		return Epoch{}, false
	}
	defer epochMu.Unlock()
	value := epochByDir[p.physical]
	if value == 0 || epochBoot == "" {
		return Epoch{}, false
	}
	return Epoch{BootID: epochBoot, Value: value}, true
}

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
		if source == SourceWatcher && path != "." && IsPrivatePath(filepath.Join(projectDir, path)) {
			continue
		}
		normalized = append(normalized, WorktreeChange{Path: path, Kind: change.Kind})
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

func physicalDir(root string) string {
	return fspath.CanonicalPath(canonicalDir(root))
}
