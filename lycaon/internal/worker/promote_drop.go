package worker

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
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
//   - a directory entry whose every changed descendant is dropped causes no creation or mode change,
//     unless a resolution of its own asks for it;
//   - a deleted directory entry, or a base directory replaced with a non-directory, with any
//     dropped descendant cannot be removed/replaced without disturbing that dropped descendant. For a
//     checkpoint its preview says which those are, see keptWithResolutions.
//
// Runs in O(N * depth + D log D) using per-directory ancestor counters.
func closeDroppedDirectories(
	work promoteWork,
	rawResolutions []api.WorkerPromoteResolution,
	expandedResolutions []api.WorkerPromoteResolution,
	allowed map[string]struct{},
) ([]api.WorkerPromoteResolution, error) {
	if (len(rawResolutions) == 0 && len(expandedResolutions) == 0) || len(allowed) == 0 {
		return expandedResolutions, nil
	}
	dirKinds, err := promoteDirectoryEntries(work, allowed)
	if err != nil {
		return nil, err
	}
	return closeDroppedDirectoriesWithKinds(dirKinds, rawResolutions, expandedResolutions, allowed), nil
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
	droppedSet, chosen := make(map[string]struct{}, len(expandedResolutions)), map[string]bool{}
	for _, res := range expandedResolutions {
		p := strings.TrimSpace(res.Path)
		if p == "" {
			continue
		}
		if api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action))) == api.WorkerPromoteResolutionActionDrop {
			droppedSet[p] = struct{}{}
		} else {
			chosen[p] = true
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
			shouldDrop = !chosen[d] && totalDesc[d] > 0 && droppedDesc[d] == totalDesc[d]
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

func promoteDirectoryEntries(work promoteWork, allowed map[string]struct{}) (map[string]promoteDirEntryKind, error) {
	out := map[string]promoteDirEntryKind{}
	if work.inspection.CheckpointID != "" {
		for _, e := range work.inspection.Entries {
			if _, ok := allowed[e.Path]; ok && !e.Deleted && e.Kind == workercompletion.ChangedEntryKindDirectory {
				out[e.Path] = promoteDirPresent
			}
		}
		return out, nil
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	for p := range allowed {
		identity, err := promote.locateIdentity(work.task, p)
		if err != nil {
			return nil, err
		}
		branch, err := promoteEntry(identity.Branch)
		if err != nil {
			return nil, err
		}
		if branch != nil && branch.IsDir() {
			out[p] = promoteDirPresent
			continue
		}
		primary, err := promoteEntry(identity.Primary)
		if err != nil {
			return nil, err
		}
		if primary != nil && primary.IsDir() {
			if branch == nil {
				out[p] = promoteDirDeleted
			} else {
				out[p] = promoteDirReplaced
			}
		}
	}
	return out, nil
}

// A directory replaced by a file leaves its children absent too.
func promoteEntry(name string) (os.FileInfo, error) {
	info, err := os.Lstat(name)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	return info, err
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
