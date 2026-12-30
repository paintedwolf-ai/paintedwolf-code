package gitcmd

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
)

// objectPlaces binds each pinned object to its holders for review and filtering.
// A path supplied by the caller already goes through namedFiles.
type objectPlaces map[string][]string

func (p Prepared) reviewObjects(ctx context.Context, tc tools.ToolContext, root string, objects []string) (objectPlaces, error) {
	if len(objects) == 0 {
		return nil, nil
	}
	if files := sandbox.LeftOutFilesFrom(ctx); files != nil && files.Key() == "" {
		return nil, nil
	}
	bound, err := p.paths.Bind(ctx, p.commandDir(), false)
	if err != nil || bound.Resolved.External {
		return nil, err
	}
	places := make(objectPlaces)
	var files []string
	for _, object := range objects {
		if _, seen := places[object]; seen {
			continue
		}
		names, unknown, err := git.ObjectPaths(ctx, root, object)
		if err != nil {
			return nil, err
		}
		for i, name := range names {
			names[i] = filepath.Join(root, filepath.FromSlash(name))
		}
		if unknown != "" {
			files = append(files, gitrepo.StoredObjectFile(root, unknown))
		}
		places[object] = names
		files = append(files, names...)
	}
	return places, tc.ReviewFileReads(ctx, files...)
}

func (places objectPlaces) folders(object, base string) []string {
	if paths := places[object]; len(paths) > 0 {
		return paths
	}
	return []string{base}
}

// An entry with several placements is omitted only when all are held.
func leaveTreeEntry(files sandbox.LeftOutFiles, folders []string, name string) bool {
	if files == nil {
		return false
	}
	at := func(dir string) string { return filepath.Join(dir, filepath.FromSlash(name)) }
	if len(folders) == 1 {
		return files.Leave(at(folders[0]))
	}
	if slices.ContainsFunc(folders, func(dir string) bool { return !files.Holds(at(dir)) }) {
		return false
	}
	for _, dir := range folders {
		files.Leave(at(dir))
	}
	return true
}

func (r leavingRead) treeFolders(shown shownObject) []string {
	if _, named := revisionPath(shown.word); named {
		return []string{shown.base}
	}
	return r.places.folders(shown.tree, r.root)
}

// A subtree comparison reports names relative to each side. Excluding a
// changed entry on either side excludes that relative name from the diff.
func (r leavingRead) heldDifference(name string) string {
	if name == "" {
		return ""
	}
	for _, side := range r.diffSides {
		folders := r.places.folders(side, r.root)
		if path, named := revisionPath(side); named {
			folders = []string{revisionFile(r.dir, r.root, path)}
		}
		if leaveTreeEntry(r.files, folders, name) {
			return name
		}
	}
	if len(r.diffSides) == 1 && r.files.Leave(filepath.Join(r.root, filepath.FromSlash(name))) {
		return name
	}
	return ""
}
