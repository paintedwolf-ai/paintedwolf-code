package overlayplan

import (
	"path"

	"github.com/lycaon/lycaon/internal/idset"
)

// PathKind is what a result makes of a path, as far as others can meet it there.
type PathKind int

const (
	// File is a path that holds or held something other than a folder.
	File PathKind = iota
	// RemovedFolder is a folder that goes, with all it holds.
	RemovedFolder
	// Folder is a folder that is added or stays.
	Folder
)

// Touching knows which results touch a path. Two changes touch when they are of
// the same path, or when one path holds the other and is more than a folder that
// stays. Two folders that stay do not touch.
type Touching struct {
	at, beneath map[pathKey][]string
	// gone are the paths under which nothing of the project stays as it was.
	gone map[pathKey][]string
}

// NewTouching starts with no results.
func NewTouching() *Touching {
	return &Touching{at: map[pathKey][]string{}, beneath: map[pathKey][]string{}, gone: map[pathKey][]string{}}
}

// Add takes in what the result named id changes.
func (t *Touching) Add(id string, paths []Path) {
	note := func(in map[pathKey][]string, at pathKey) {
		if ids := in[at]; len(ids) == 0 || ids[len(ids)-1] != id {
			in[at] = append(ids, id)
		}
	}
	for _, p := range paths {
		note(t.at, p.key())
		if p.Kind != Folder {
			note(t.gone, p.key())
		}
		p.eachParent(func(parent pathKey) { note(t.beneath, parent) })
	}
}

// By names the results that touch a path, the one it comes from included.
func (t *Touching) By(p Path) []string {
	touching := [][]string{t.gone[p.key()]}
	if p.Kind != Folder {
		touching = append(touching, t.at[p.key()], t.beneath[p.key()])
	}
	p.eachParent(func(parent pathKey) { touching = append(touching, t.gone[parent]) })
	return idset.UnionSorted(touching...)
}

func (p Path) eachParent(visit func(pathKey)) {
	for rel := path.Dir(p.Rel); rel != "." && rel != "/"; rel = path.Dir(rel) {
		visit(pathKey{p.RootID, rel})
	}
}
