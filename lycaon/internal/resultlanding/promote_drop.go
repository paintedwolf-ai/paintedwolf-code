package resultlanding

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

type promoteDirEntryKind uint8

const (
	promoteDirPresent  promoteDirEntryKind = 1
	promoteDirDeleted  promoteDirEntryKind = 2
	promoteDirReplaced promoteDirEntryKind = 3
)

// expandResolutionDropFolders expands folder drops into every matching allowed path
// (itself and every path below it by path segment), whether or not the folder itself
// is in allowed. Overlapping folder/child drops are deterministically deduplicated.
func expandResolutionDropFolders(resolutions []api.WorkerPromoteResolution, allowed map[string]struct{}) []api.WorkerPromoteResolution {
	allowedSorted := make([]string, 0, len(allowed))
	for f := range allowed {
		allowedSorted = append(allowedSorted, f)
	}
	sort.Strings(allowedSorted)

	var nonDrops []api.WorkerPromoteResolution
	droppedSet := make(map[string]struct{})
	for _, res := range resolutions {
		p := strings.TrimSpace(res.Path)
		if res.Action != api.WorkerPromoteResolutionActionDrop || p == "" {
			nonDrops = append(nonDrops, res)
			continue
		}
		clean := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")
		if clean == "" || clean == "." {
			continue
		}
		if _, ok := allowed[clean]; ok {
			droppedSet[clean] = struct{}{}
		}
		prefix := clean + "/"
		idx := sort.SearchStrings(allowedSorted, prefix)
		for i := idx; i < len(allowedSorted) && strings.HasPrefix(allowedSorted[i], prefix); i++ {
			droppedSet[allowedSorted[i]] = struct{}{}
		}
	}
	droppedSorted := make([]string, 0, len(droppedSet))
	for p := range droppedSet {
		droppedSorted = append(droppedSorted, p)
	}
	sort.Strings(droppedSorted)

	out := make([]api.WorkerPromoteResolution, 0, len(nonDrops)+len(droppedSorted))
	out = append(out, nonDrops...)
	for _, p := range droppedSorted {
		out = append(out, api.WorkerPromoteResolution{Path: p, Action: api.WorkerPromoteResolutionActionDrop})
	}
	return out
}

// closeDroppedDirectories adds implicit drops for directory entries that must neither
// be created, removed, nor replaced:
//   - a directory entry whose every changed descendant is dropped causes no creation or mode change;
//   - a deleted directory entry, or a base directory replaced with a non-directory, with any
//     dropped descendant cannot be removed/replaced without disturbing that dropped descendant.
//
// Runs in O(N * depth + D log D) using per-directory ancestor counters.
func closeDroppedDirectories(
	work promoteWork,
	rawResolutions []api.WorkerPromoteResolution,
	expandedResolutions []api.WorkerPromoteResolution,
	allowed map[string]struct{},
) []api.WorkerPromoteResolution {

	if (len(rawResolutions) == 0 && len(expandedResolutions) == 0) || len(allowed) == 0 {
		return expandedResolutions
	}
	dirKinds := promoteDirectoryEntries(work, allowed)
	return closeDroppedDirectoriesWithKinds(dirKinds, rawResolutions, expandedResolutions, allowed)
}

func closeDroppedDirectoriesWithKinds(
	dirKinds map[string]promoteDirEntryKind,
	rawResolutions []api.WorkerPromoteResolution,
	expandedResolutions []api.WorkerPromoteResolution,
	allowed map[string]struct{},
) []api.WorkerPromoteResolution {

	if len(dirKinds) == 0 {
		return expandedResolutions
	}
	droppedSet := make(map[string]struct{}, len(expandedResolutions))
	for _, res := range expandedResolutions {
		if api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action))) == api.WorkerPromoteResolutionActionDrop {
			if p := strings.TrimSpace(res.Path); p != "" {
				droppedSet[p] = struct{}{}
			}
		}
	}
	rawDroppedAncestors := make(map[string]bool)
	for _, res := range rawResolutions {
		if api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action))) != api.WorkerPromoteResolutionActionDrop {
			continue
		}
		clean := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(res.Path))), "/")
		if clean == "" || clean == "." {
			continue
		}
		for parent := slashParent(clean); parent != ""; parent = slashParent(parent) {
			if _, isDir := dirKinds[parent]; isDir {
				rawDroppedAncestors[parent] = true
			}
		}
	}
	if len(droppedSet) == 0 && len(rawDroppedAncestors) == 0 {
		return expandedResolutions
	}

	totalDesc := make(map[string]int, len(dirKinds))
	droppedDesc := make(map[string]int, len(dirKinds))
	for p := range allowed {
		_, isDropped := droppedSet[p]
		for parent := slashParent(p); parent != ""; parent = slashParent(parent) {
			if _, isDir := dirKinds[parent]; isDir {
				totalDesc[parent]++
				if isDropped {
					droppedDesc[parent]++
				}
			}
		}
	}

	dirs := make([]string, 0, len(dirKinds))
	for d := range dirKinds {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool {
		di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/")
		if di != dj {
			return di > dj
		}
		if len(dirs[i]) != len(dirs[j]) {
			return len(dirs[i]) > len(dirs[j])
		}
		return dirs[i] < dirs[j]
	})

	out := append([]api.WorkerPromoteResolution(nil), expandedResolutions...)
	for _, d := range dirs {
		if _, already := droppedSet[d]; already {
			continue
		}
		shouldDrop := false
		switch dirKinds[d] {
		case promoteDirDeleted, promoteDirReplaced:
			shouldDrop = droppedDesc[d] > 0 || rawDroppedAncestors[d]
		case promoteDirPresent:
			shouldDrop = totalDesc[d] > 0 && droppedDesc[d] == totalDesc[d]
		}
		if shouldDrop {
			droppedSet[d] = struct{}{}
			out = append(out, api.WorkerPromoteResolution{Path: d, Action: api.WorkerPromoteResolutionActionDrop})
			for anc := slashParent(d); anc != ""; anc = slashParent(anc) {
				if _, isDir := dirKinds[anc]; isDir {
					droppedDesc[anc]++
				}
			}
		}
	}
	return out
}

func slashParent(p string) string {
	idx := strings.LastIndexByte(p, '/')
	if idx <= 0 {
		return ""
	}
	return p[:idx]
}

func checkpointDirectoryEntries(manifest checkpoint.Manifest, roots []projectroot.RootRef, allowed map[string]struct{}) map[string]promoteDirEntryKind {
	out := map[string]promoteDirEntryKind{}
	for _, entry := range manifest.Entries {
		rel := session.QualifyCheckpointPath(entry.Path, roots)
		if _, ok := allowed[rel]; !ok {
			continue
		}
		if (entry.Deleted || entry.Kind == layeredfs.EntryAbsent) && entry.Base.Kind == layeredfs.EntryDirectory {
			out[rel] = promoteDirDeleted
		} else if entry.Base.Kind == layeredfs.EntryDirectory && entry.Kind != layeredfs.EntryDirectory {
			out[rel] = promoteDirReplaced
		} else if !entry.Deleted && entry.Kind == layeredfs.EntryDirectory {
			out[rel] = promoteDirPresent
		}
	}
	return out
}

func promoteDirectoryEntries(work promoteWork, allowed map[string]struct{}) map[string]promoteDirEntryKind {
	if work.task == nil {
		return nil
	}
	out := map[string]promoteDirEntryKind{}
	if work.effectiveManifest != nil {
		return checkpointDirectoryEntries(*work.effectiveManifest, work.roots, allowed)
	}
	if _, manifest, hasCheckpoint, err := session.OpenTaskCheckpointStore(work.task, work.checkpointID); err == nil && hasCheckpoint {
		return checkpointDirectoryEntries(manifest, work.roots, allowed)
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	for p := range allowed {
		identity, err := promote.locateIdentity(work.task, p)
		if err != nil {
			continue
		}
		bInfo, bErr := os.Lstat(identity.Branch)
		if bErr == nil {
			if bInfo.IsDir() {
				out[p] = promoteDirPresent
			} else if pInfo, pErr := os.Lstat(identity.Primary); pErr == nil && pInfo.IsDir() {
				out[p] = promoteDirReplaced
			}
			continue
		}
		if os.IsNotExist(bErr) {
			if pInfo, pErr := os.Lstat(identity.Primary); pErr == nil && pInfo.IsDir() {
				out[p] = promoteDirDeleted
			}
		}
	}
	return out
}

func partitionPromoteResolutions(validated []string, resolutionByPath map[string]api.WorkerPromoteResolution) (applied, dropped []string) {
	for _, p := range validated {
		if res, ok := resolutionByPath[p]; ok && api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action))) == api.WorkerPromoteResolutionActionDrop {
			dropped = append(dropped, p)
			continue
		}
		applied = append(applied, p)
	}
	return applied, dropped
}
