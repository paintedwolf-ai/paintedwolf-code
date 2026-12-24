package tools

import (
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// FilePlacer tells where files lie among the caller's attached folders. A
// worker's copy of a file has the place of the file it copies.
type FilePlacer struct {
	folders []placedFolder
	areas   projectroot.SessionAreas
}

type placedFolder struct {
	root projectroot.RootRef
	// dir is the caller's copy of the folder and home the folder itself.
	dir, home string
}

// NewFilePlacer resolves the caller's folders once for placing many files.
func NewFilePlacer(tc ToolContext) FilePlacer {
	placer := FilePlacer{areas: projectroot.SessionAreas{
		Scratch: fspath.CanonicalPath(tc.Host.SessionScratchDir), Output: fspath.CanonicalPath(tc.Host.SessionOutputDir),
	}}
	for _, root := range AttachedFolders(tc) {
		dir, err := CallerRootDir(tc, root)
		if err != nil {
			continue
		}
		placer.folders = append(placer.folders, placedFolder{root: root, dir: fspath.CanonicalPath(dir), home: fspath.CanonicalPath(root.Path)})
	}
	return placer
}

// AttachedFolders are the project's folders, without the host's namespaces and
// the approved folders outside the project.
func AttachedFolders(tc ToolContext) []projectroot.RootRef {
	return slices.DeleteFunc(slices.Clone(tc.Source.Roots), func(root projectroot.RootRef) bool {
		return root.External || root.Outside || root.Path == ""
	})
}

// Of returns the places of the file at path: of the entry itself and, for a
// link, of the file it leads to. Nested folders each give a place.
func (p FilePlacer) Of(path string) []projectroot.Place {
	entry := filepath.Join(fspath.CanonicalPath(filepath.Dir(path)), filepath.Base(path))
	places := p.at(entry)
	if target := fspath.CanonicalPath(path); target != "" && target != entry {
		places = append(places, p.at(target)...)
	}
	return places
}

// Below returns the places of the entry rel below the folder at dir.
func (p FilePlacer) Below(dir, rel string) []projectroot.Place {
	return p.at(filepath.Join(fspath.CanonicalPath(dir), rel))
}

// Deepest returns the place, after links, in the innermost folder that holds
// the file.
func (p FilePlacer) Deepest(path string) projectroot.Place {
	target := fspath.CanonicalPath(path)
	if target == "" {
		return projectroot.Place{}
	}
	return InnermostPlace(p.at(target))
}

// InnermostPlace picks the place in the innermost folder.
func InnermostPlace(places []projectroot.Place) projectroot.Place {
	return slices.MinFunc(places, func(a, b projectroot.Place) int { return len(a.Rel) - len(b.Rel) })
}

func (p FilePlacer) at(abs string) []projectroot.Place {
	folds := confine.FoldsCase(abs)
	var places []projectroot.Place
	for _, folder := range p.folders {
		rel, err := filepath.Rel(folder.dir, abs)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		places = append(places, projectroot.Place{
			Root: folder.root, Rel: filepath.ToSlash(rel), Abs: filepath.ToSlash(filepath.Join(folder.home, rel)), FoldsCase: folds,
		})
	}
	if len(places) > 0 {
		return places
	}
	place := projectroot.Place{Rel: filepath.ToSlash(abs), Abs: filepath.ToSlash(abs), FoldsCase: folds}
	if address, ok := p.areas.DisplayAbs(abs, "@"); ok {
		place.Rel = address
	}
	return []projectroot.Place{place}
}
