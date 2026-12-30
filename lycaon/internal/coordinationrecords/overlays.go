package coordinationrecords

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
)

func (d Deps) readOverlayPaths(ctx context.Context, req recordrelations.Request) ([]recordrelations.OverlayPathsRow, []recordrelations.Incomplete, error) {
	if d.IsWorker && strings.TrimSpace(d.WorkerID) == "" {
		// Fail closed: missing worker identity never broadens overlay reach.
		return nil, nil, nil
	}
	filterOverlay, _ := req.Equal["overlay_id"].(string)
	filterWorker, _ := req.Equal["worker_id"].(string)
	filterRoot, _ := req.Equal["root_id"].(string)
	entries, gaps, err := d.Overlays.OverlayPaths(ctx, d.effectiveRootSession(), filterOverlay, filterWorker)
	if err != nil {
		return nil, nil, err
	}
	type key struct{ overlayID, rootID, path string }
	seen := map[key]bool{}
	var out []recordrelations.OverlayPathsRow
	hidden := false
	unreadable := false

	top := d.topology()
	for _, e := range entries {
		overlayID := strings.TrimSpace(e.OverlayID)
		workerID := strings.TrimSpace(e.WorkerID)
		rootID := strings.TrimSpace(e.RootID)
		p := cleanOverlayPath(e.Path)
		if overlayID == "" || workerID == "" || p == "" {
			unreadable = true
			continue
		}
		if filterOverlay != "" && overlayID != filterOverlay {
			continue
		}
		if filterWorker != "" && workerID != filterWorker {
			continue
		}
		if filterRoot != "" && rootID != filterRoot {
			continue
		}
		if !top.CanSeeCoordinationRow(recordrelations.OverlayPaths, workerID, "") {
			hidden = true
			continue
		}
		if d.VisibleRoots != nil && rootID != "" && !d.VisibleRoots[rootID] {
			hidden = true
			continue
		}
		k := key{overlayID: overlayID, rootID: rootID, path: p}
		if seen[k] {
			continue
		}
		seen[k] = true
		changeKind := strings.TrimSpace(e.ChangeKind)
		if changeKind == "" {
			changeKind = "unknown"
		}
		out = append(out, recordrelations.OverlayPathsRow{
			OverlayId:    overlayID,
			WorkerId:     workerID,
			RootId:       rootID,
			Path:         p,
			ChangeKind:   changeKind,
			Complete:     boolInt64(e.Complete),
			RowUntrusted: true,
		})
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
	if hidden && !slices.ContainsFunc(gaps, func(g recordrelations.Incomplete) bool { return g.Reason == recordrelations.ReasonWithheld }) {
		gaps = append(gaps, d.gap(recordrelations.ReasonWithheld, true)...)
	}
	gaps = append(gaps, d.gap(recordrelations.ReasonUnreadable, unreadable)...)
	return out, gaps, nil
}

func cleanOverlayPath(raw string) string {
	p := filepath.ToSlash(filepath.Clean(raw))
	if p == "" || p == "." || sandbox.HasParentTraversal(p) {
		return ""
	}
	return p
}
