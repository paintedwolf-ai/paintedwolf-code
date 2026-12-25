package coordinationrecords

import (
	"context"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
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
	if d.IsWorker && strings.TrimSpace(d.WorkerID) == "" {
		// Fail closed: missing worker identity never broadens overlay reach.
		return nil, nil
	}
	type overlayBatch struct {
		entries        []OverlayPathEntry
		onlySelfWorker bool
	}
	var batches []overlayBatch
	if d.IsWorker {
		selfEntries, err := d.Overlays.OverlayPaths(ctx, d.selfParentSession())
		if err != nil {
			return nil, err
		}
		batches = append(batches, overlayBatch{entries: selfEntries, onlySelfWorker: true})
		if readerSess := d.readerSession(); readerSess != "" && readerSess != d.selfParentSession() {
			ownEntries, err := d.Overlays.OverlayPaths(ctx, readerSess)
			if err != nil {
				return nil, err
			}
			batches = append(batches, overlayBatch{entries: ownEntries})
		}
	} else {
		entries, err := d.Overlays.OverlayPaths(ctx, d.readerSession())
		if err != nil {
			return nil, err
		}
		batches = append(batches, overlayBatch{entries: entries})
	}
	filterOverlay, _ := req.Equal["overlay_id"].(string)
	filterWorker, _ := req.Equal["worker_id"].(string)
	filterRoot, _ := req.Equal["root_id"].(string)
	type key struct{ overlayID, rootID, path string }
	seen := map[key]bool{}
	var out []recordrelations.OverlayPathsRow

	for _, batch := range batches {
		for _, e := range batch.entries {
			overlayID := strings.TrimSpace(e.OverlayID)
			workerID := strings.TrimSpace(e.WorkerID)
			rootID := strings.TrimSpace(e.RootID)
			p := cleanOverlayPath(e.Path)
			if overlayID == "" || workerID == "" || p == "" {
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
			if batch.onlySelfWorker && workerID != d.WorkerID {
				continue
			}
			if d.VisibleRoots != nil && rootID != "" && !d.VisibleRoots[rootID] {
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
