package worker

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

type promoteDirEntryKind uint8

const (
	promoteDirPresent promoteDirEntryKind = 1
	promoteDirDeleted promoteDirEntryKind = 2
)

// expandResolutionDropFolders expands folder drops into every matching allowed path
// (itself and every path below it by path segment), whether or not the folder itself
// is in allowed.
func expandResolutionDropFolders(resolutions []api.WorkerPromoteResolution, allowed map[string]struct{}) []api.WorkerPromoteResolution {
	var out []api.WorkerPromoteResolution
	allowedSorted := make([]string, 0, len(allowed))
	for f := range allowed {
		allowedSorted = append(allowedSorted, f)
	}
	sort.Strings(allowedSorted)
	for _, res := range resolutions {
		p := strings.TrimSpace(res.Path)
		if res.Action != api.WorkerPromoteResolutionActionDrop || p == "" {
			out = append(out, res)
			continue
		}
		clean := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")
		if clean == "" || clean == "." {
			continue
		}
		if _, ok := allowed[clean]; ok {
			out = append(out, api.WorkerPromoteResolution{Path: clean, Action: api.WorkerPromoteResolutionActionDrop})
		}
		prefix := clean + "/"
		for _, f := range allowedSorted {
			if strings.HasPrefix(f, prefix) {
				out = append(out, api.WorkerPromoteResolution{Path: f, Action: api.WorkerPromoteResolutionActionDrop})
			}
		}
	}
	return out
}

// closeDroppedDirectories adds implicit drops for directory entries that must neither
// be created nor removed:
//   - a directory entry whose every changed descendant is dropped causes no creation or mode change;
//   - a deleted directory entry with any dropped descendant cannot be removed without
//     disturbing that dropped descendant.
func closeDroppedDirectories(work promoteWork, resolutions []api.WorkerPromoteResolution, allowed map[string]struct{}) []api.WorkerPromoteResolution {
	if len(resolutions) == 0 || len(allowed) == 0 {
		return resolutions
	}
	dirKinds := promoteDirectoryEntries(work, allowed)
	if len(dirKinds) == 0 {
		return resolutions
	}
	droppedSet := make(map[string]struct{}, len(resolutions))
	for _, res := range resolutions {
		if api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action))) == api.WorkerPromoteResolutionActionDrop {
			if p := strings.TrimSpace(res.Path); p != "" {
				droppedSet[p] = struct{}{}
			}
		}
	}
	if len(droppedSet) == 0 {
		return resolutions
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
	out := append([]api.WorkerPromoteResolution(nil), resolutions...)
	for _, d := range dirs {
		if _, already := droppedSet[d]; already {
			continue
		}
		prefix := d + "/"
		totalDesc := 0
		droppedDesc := 0
		for p := range allowed {
			if !strings.HasPrefix(p, prefix) {
				continue
			}
			totalDesc++
			if _, ok := droppedSet[p]; ok {
				droppedDesc++
			}
		}
		shouldDrop := false
		switch dirKinds[d] {
		case promoteDirDeleted:
			shouldDrop = droppedDesc > 0
		case promoteDirPresent:
			shouldDrop = totalDesc > 0 && droppedDesc == totalDesc
		}
		if shouldDrop {
			droppedSet[d] = struct{}{}
			out = append(out, api.WorkerPromoteResolution{Path: d, Action: api.WorkerPromoteResolutionActionDrop})
		}
	}
	return out
}

func promoteDirectoryEntries(work promoteWork, allowed map[string]struct{}) map[string]promoteDirEntryKind {
	if work.task == nil {
		return nil
	}
	out := map[string]promoteDirEntryKind{}
	if _, manifest, hasCheckpoint, err := session.OpenTaskCheckpointStore(work.task, work.checkpointID); err == nil && hasCheckpoint {
		for _, entry := range manifest.Entries {
			rel := session.QualifyCheckpointPath(entry.Path, work.roots)
			if _, ok := allowed[rel]; !ok {
				continue
			}
			if (entry.Deleted || entry.Kind == layeredfs.EntryAbsent) && entry.Base.Kind == layeredfs.EntryDirectory {
				out[rel] = promoteDirDeleted
			} else if !entry.Deleted && entry.Kind == layeredfs.EntryDirectory {
				out[rel] = promoteDirPresent
			}
		}
		return out
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	for p := range allowed {
		identity, err := promote.locateIdentity(work.task, p)
		if err != nil {
			continue
		}
		if info, err := os.Lstat(identity.Branch); err == nil {
			if info.IsDir() {
				out[p] = promoteDirPresent
			}
			continue
		} else if os.IsNotExist(err) {
			if info, pErr := os.Lstat(identity.Primary); pErr == nil && info.IsDir() {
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
