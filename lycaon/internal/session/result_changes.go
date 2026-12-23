package session

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChangeKind is how a result changes one path.
type ChangeKind string

const (
	ChangeAdded    ChangeKind = "added"
	ChangeModified ChangeKind = "modified"
	ChangeDeleted  ChangeKind = "deleted"
	ChangeRenamed  ChangeKind = "renamed"
	ChangeUnknown  ChangeKind = "unknown"
)

// ResultChange is one path a result changes, identified by its root.
type ResultChange struct {
	RootID, Rel string
	Kind        ChangeKind
	// RenamedFrom is the path in the same root the file moved from.
	RenamedFrom string

	before, after string
}

// ResultChanges lists the paths a settled result changes from what the host
// stored for it: its checkpoint or its sealed overlay. ok is false when the
// host holds neither, so the caller has no inventory rather than an empty one.
func ResultChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (changes []ResultChange, ok bool, err error) {
	if err := ctx.Err(); err != nil || task == nil {
		return nil, false, err
	}
	_, manifest, found, err := OpenTaskCheckpointStore(task, "")
	switch {
	case err != nil:
		return nil, false, err
	case found:
		for _, e := range manifest.Entries {
			if c, file := checkpointChange(e); file {
				changes = append(changes, c)
			}
		}
	case strings.TrimSpace(task.WorkspaceOverlayPath) != "" && strings.TrimSpace(task.WorkspaceBaselinePath) != "":
		err := workspacebaseline.EachOverlayChange(ctx, task.WorkspaceBaselinePath, task.WorkspaceOverlayPath, roots, func(c workspacebaseline.OverlayChange) error {
			changes = append(changes, overlayChange(c))
			return nil
		})
		if err != nil {
			return nil, false, err
		}
	default:
		return nil, false, nil
	}
	kept := changes[:0]
	for _, c := range changes {
		if c.Rel != "." && !promotionstate.OmitOverlayPromotePath(c.Rel) {
			kept = append(kept, c)
		}
	}
	pairRenames(kept)
	return kept, true, nil
}

// StoredPaths lists the files a settled result changes, for the landing plan.
// ok is false when the host holds no inventory it can read.
func StoredPaths(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (paths []overlayplan.Path, ok bool) {
	changes, ok, err := ResultChanges(ctx, task, roots)
	if err != nil {
		slog.WarnContext(ctx, "read a result's stored changes", "job_id", task.ID, "error", err)
		return nil, false
	}
	for _, c := range changes {
		paths = append(paths, overlayplan.Path{RootID: c.RootID, Rel: c.Rel})
	}
	return paths, ok
}

// ResultReadable reports whether the promoter can read what the host stored
// for a result: a manifest in another format is not merged.
func ResultReadable(ctx context.Context, task *api.WorkerTask) bool {
	if _, _, found, err := OpenTaskCheckpointStore(task, ""); err != nil || found {
		return err == nil
	}
	overlay := strings.TrimSpace(task.WorkspaceOverlayPath)
	if overlay == "" {
		return true
	}
	reader, err := workspacebaseline.Open(ctx, overlay, workspacebaseline.ContentStore(overlay))
	if err != nil {
		return false
	}
	return reader.Close() == nil
}

// checkpointChange is what an entry does to the file at its path. file is false
// when the path held no file before or after: the manifest records folders too.
func checkpointChange(e checkpoint.ManifestEntry) (c ResultChange, file bool) {
	c = ResultChange{RootID: e.Path.RootID, Rel: filepath.ToSlash(filepath.Clean(e.Path.Rel)), Kind: ChangeModified}
	noFile := func(kind layeredfs.EntryKind) bool {
		return kind == layeredfs.EntryAbsent || kind == layeredfs.EntryDirectory
	}
	removed := e.Deleted || noFile(e.Kind)
	switch {
	case noFile(e.Base.Kind) && removed, e.Base.Kind == "" && e.Kind == layeredfs.EntryDirectory:
		return ResultChange{}, false
	case removed:
		c.Kind = ChangeDeleted
	case noFile(e.Base.Kind):
		c.Kind = ChangeAdded
	case e.Base.Kind == "":
		c.Kind = ChangeUnknown
	}
	if e.Base.Kind == layeredfs.EntryRegular {
		c.before = e.Base.SHA256
	}
	if !removed && e.Kind == layeredfs.EntryRegular && e.Final.Size > 0 {
		c.after = e.Final.SHA256
	}
	return c, true
}

func overlayChange(o workspacebaseline.OverlayChange) ResultChange {
	c := ResultChange{RootID: o.RootID, Rel: filepath.ToSlash(filepath.Clean(o.Rel)), Kind: ChangeModified}
	if o.BaseExists && o.Base.LinkTarget == "" {
		c.before = o.Base.SHA256
	}
	switch {
	case o.Final.Deleted:
		c.Kind = ChangeDeleted
	case !o.BaseExists:
		c.Kind = ChangeAdded
	}
	if c.Kind != ChangeDeleted && o.Final.LinkTarget == "" && o.Final.Size > 0 {
		c.after = o.Final.SHA256
	}
	return c
}

// pairRenames marks an added file as renamed when exactly one file deleted from
// the same root held its bytes and no other added file holds them. Stored
// manifests keep each path's two ends, not the move between them. The old path
// keeps its own deleted row, because the result does change it.
func pairRenames(changes []ResultChange) {
	type end struct{ root, sha string }
	added, deleted := map[end][]int{}, map[end][]int{}
	for i, c := range changes {
		switch {
		case c.Kind == ChangeAdded && c.after != "":
			added[end{c.RootID, c.after}] = append(added[end{c.RootID, c.after}], i)
		case c.Kind == ChangeDeleted && c.before != "":
			deleted[end{c.RootID, c.before}] = append(deleted[end{c.RootID, c.before}], i)
		}
	}
	for at, to := range added {
		if from := deleted[at]; len(to) == 1 && len(from) == 1 {
			changes[to[0]].Kind = ChangeRenamed
			changes[to[0]].RenamedFrom = changes[from[0]].Rel
		}
	}
}
