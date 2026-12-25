package coordinationrecords

import (
	"context"
	"path/filepath"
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
	entries, err := d.Overlays.OverlayPaths(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterOverlay, _ := req.Equal["overlay_id"].(string)
	filterWorker, _ := req.Equal["worker_id"].(string)
	filterRoot, _ := req.Equal["root_id"].(string)
	type key struct{ overlayID, rootID, path string }
	seen := map[key]bool{}
	var out []recordrelations.OverlayPathsRow
	hidden := false
	excludedByID := false

	for _, e := range entries {
		overlayID := strings.TrimSpace(e.OverlayID)
		workerID := strings.TrimSpace(e.WorkerID)
		rootID := strings.TrimSpace(e.RootID)
		if overlayID == "" || workerID == "" {
			continue
		}
		if filterOverlay != "" && overlayID != filterOverlay {
			continue
		}
		if filterWorker != "" && workerID != filterWorker {
			continue
		}
		if d.IsWorker && workerID != d.WorkerID {
			if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.OverlayPaths, req, map[string]string{
				"overlay_id": overlayID,
				"worker_id":  workerID,
			}) {
				excludedByID = true
			}
			continue
		}
		p := cleanOverlayPath(e.Path)
		if p == "" {
			continue
		}
		if filterRoot != "" && rootID != filterRoot {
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
	if gaps := recordrelations.WithheldWorkerRecord(recordrelations.OverlayPaths, req, excludedByID); len(gaps) > 0 {
		return out, gaps, nil
	}
	return out, d.gap(recordrelations.ReasonWithheld, hidden), nil
}

func cleanOverlayPath(raw string) string {
	p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
	if p == "" || p == "." || sandbox.HasParentTraversal(p) {
		return ""
	}
	return p
}
