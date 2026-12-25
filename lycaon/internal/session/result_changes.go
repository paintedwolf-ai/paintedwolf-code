package session

import (
	"context"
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
func ResultChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, round string) (changes []ResultChange, ok bool, err error) {
	if err := ctx.Err(); err != nil || task == nil {
		return nil, false, err
	}
	manifest, stored, err := resultManifest(task, round)
	switch {
	case err != nil:
		return nil, false, err
	case stored:
		return ManifestChanges(manifest), true, nil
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
	return listed(changes), true, nil
}

// resultManifest reads the checkpoint a result is stored in, if it is in one.
func resultManifest(task *api.WorkerTask, round string) (manifest checkpoint.Manifest, stored bool, err error) {
	id := TaskCheckpointID(task, round)
	if id == "" {
		return manifest, false, nil
	}
	_, manifest, _, err = OpenTaskCheckpointStore(task, id)
	return manifest, err == nil, err
}

// ManifestChanges lists the paths that the changes in a manifest are about.
func ManifestChanges(manifest checkpoint.Manifest) []ResultChange {
	var changes []ResultChange
	for _, e := range manifest.Entries {
		if c, file := checkpointChange(e); file {
			changes = append(changes, c)
		}
	}
	return listed(changes)
}

func listed(changes []ResultChange) []ResultChange {
	kept := changes[:0]
	for _, c := range changes {
		if landable(c.Rel) {
			kept = append(kept, c)
		}
	}
	pairRenames(kept)
	return kept
}

func landable(rel string) bool {
	return rel != "." && !promotionstate.OmitOverlayPromotePath(rel)
}

// StoredPaths lists what a settled result changes, for the landing plan. Folders
// are in it only if a checkpoint stores the result. ok is false when the host
// holds no list.
func StoredPaths(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, round string) (paths []overlayplan.Path, ok bool, err error) {
	if err := ctx.Err(); err != nil || task == nil {
		return nil, false, err
	}
	manifest, stored, err := resultManifest(task, round)
	if err != nil {
		return nil, false, err
	}
	if stored {
		for _, e := range manifest.Entries {
			if p := ManifestPath(e); landable(p.Rel) {
				paths = append(paths, p)
			}
		}
		return paths, true, nil
	}
	changes, ok, err := ResultChanges(ctx, task, roots, round)
	if err != nil {
		return nil, false, err
	}
	for _, c := range changes {
		paths = append(paths, overlayplan.Path{RootID: c.RootID, Rel: c.Rel})
	}
	return paths, ok, nil
}

// ManifestPath is the path of an entry with what the entry makes of it.
func ManifestPath(e checkpoint.ManifestEntry) overlayplan.Path {
	p := overlayplan.Path{RootID: e.Path.RootID, Rel: filepath.ToSlash(filepath.Clean(e.Path.Rel))}
	removed := e.Deleted || e.Kind == layeredfs.EntryAbsent
	switch {
	case !holdsNoFile(e.Base.Kind), !removed && e.Kind != layeredfs.EntryDirectory, removed && e.Base.Kind == "":
		p.Kind = overlayplan.File
	case removed && e.Base.Kind == layeredfs.EntryDirectory, !removed && e.DirectoryReplaced:
		p.Kind = overlayplan.RemovedFolder
	default:
		p.Kind = overlayplan.Folder
	}
	return p
}

// holdsNoFile reports a path that held a folder or nothing, or is not said to have held a file.
func holdsNoFile(base layeredfs.EntryKind) bool {
	return base == layeredfs.EntryAbsent || base == layeredfs.EntryDirectory || base == ""
}

// checkpointChange is what an entry does to the file at its path. file is false
// when the path held no file before or after: the manifest records folders too.
func checkpointChange(e checkpoint.ManifestEntry) (c ResultChange, file bool) {
	p := ManifestPath(e)
	if p.Kind != overlayplan.File {
		return ResultChange{}, false
	}
	c = ResultChange{RootID: p.RootID, Rel: p.Rel, Kind: ChangeModified}
	removed := e.Deleted || e.Kind == layeredfs.EntryAbsent || e.Kind == layeredfs.EntryDirectory
	switch {
	case removed:
		c.Kind = ChangeDeleted
	case e.Base.Kind == "":
		c.Kind = ChangeUnknown
	case holdsNoFile(e.Base.Kind):
		c.Kind = ChangeAdded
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
