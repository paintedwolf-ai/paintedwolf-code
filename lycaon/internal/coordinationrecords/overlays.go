package coordinationrecords

import (
	"context"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// RootedOverlap describes a path changed by two or more overlays in the same root.
type RootedOverlap struct {
	RootID     string
	Path       string
	OverlayIDs []string
}

// OverlapsByRoot computes path overlaps per (root_id, path) so identical
// relative paths in distinct roots never overlap.
func OverlapsByRoot(rows []recordrelations.OverlayPathsRow) []RootedOverlap {
	type key struct{ rootID, path string }
	byKey := map[key]map[string]bool{}
	for _, r := range rows {
		k := key{rootID: r.RootId, path: r.Path}
		if byKey[k] == nil {
			byKey[k] = map[string]bool{}
		}
		byKey[k][r.OverlayId] = true
	}
	var out []RootedOverlap
	for k, overlays := range byKey {
		if len(overlays) < 2 {
			continue
		}
		ids := make([]string, 0, len(overlays))
		for id := range overlays {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		out = append(out, RootedOverlap{RootID: k.rootID, Path: k.path, OverlayIDs: ids})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RootID != out[j].RootID {
			return out[i].RootID < out[j].RootID
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func (d Deps) readOverlayPaths(ctx context.Context, req recordrelations.Request) ([]recordrelations.OverlayPathsRow, error) {
	tasks, err := d.Workers.WorkerTasks(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	filterOverlay, _ := req.Equal["overlay_id"].(string)
	filterWorker, _ := req.Equal["worker_id"].(string)
	type key struct{ overlayID, rootID, path string }
	seen := map[key]bool{}
	var out []recordrelations.OverlayPathsRow

	for _, task := range tasks {
		overlayID := strings.TrimSpace(task.OverlayID)
		if overlayID == "" {
			overlayID = strings.TrimSpace(task.ResultHandle)
		}
		if overlayID == "" {
			continue
		}
		workerID := strings.TrimSpace(task.WorkerRecordID)
		if workerID == "" {
			workerID = strings.TrimSpace(task.WorkerName)
		}
		if filterOverlay != "" && overlayID != filterOverlay {
			continue
		}
		if filterWorker != "" && workerID != filterWorker {
			continue
		}
		if d.IsWorker && d.WorkerID != "" && workerID != d.WorkerID {
			continue
		}
		rootID := strings.TrimSpace(task.WorkspaceRootID)
		if d.VisibleRoots != nil && rootID != "" && !d.VisibleRoots[rootID] {
			continue
		}
		diffByPath := map[string]api.WorkerDiffStat{}
		var rawPaths []string
		complete := int64(1)
		if task.Result != nil && task.Result.ChangeReport != nil {
			rawPaths = task.Result.ChangeReport.ChangedPaths
			for _, st := range task.Result.ChangeReport.DiffStat {
				p := cleanOverlayPath(st.Path)
				if p != "" {
					diffByPath[p] = st
				}
			}
		}
		if len(rawPaths) == 0 {
			rawPaths = task.TouchedPaths
		}
		for _, raw := range rawPaths {
			p := cleanOverlayPath(raw)
			if p == "" {
				continue
			}
			k := key{overlayID: overlayID, rootID: rootID, path: p}
			if seen[k] {
				continue
			}
			seen[k] = true
			var added, deleted *int64
			if st, ok := diffByPath[p]; ok {
				added = int64Ptr(int64(st.Insertions))
				deleted = int64Ptr(int64(st.Deletions))
			}
			out = append(out, recordrelations.OverlayPathsRow{
				OverlayId:    overlayID,
				WorkerId:     workerID,
				RootId:       rootID,
				Path:         p,
				ChangeKind:   "modified",
				Added:        added,
				Deleted:      deleted,
				Complete:     complete,
				RowUntrusted: true,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OverlayId != out[j].OverlayId {
			return out[i].OverlayId < out[j].OverlayId
		}
		if out[i].RootId != out[j].RootId {
			return out[i].RootId < out[j].RootId
		}
		return out[i].Path < out[j].Path
	})
	return out, nil
}

func cleanOverlayPath(raw string) string {
	p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
	if p == "" || p == "." || sandbox.HasParentTraversal(p) {
		return ""
	}
	return p
}
