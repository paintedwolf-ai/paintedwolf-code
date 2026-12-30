// Package lockfile reads which of a project's own requirements bring a locked
// package in, from what the lock file itself records.
package lockfile

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"slices"
)

// ErrFormat is a lock file whose layout this package does not read.
var ErrFormat = errors.New("lock file layout is not supported")

// Package is one locked package.
type Package struct{ Name, Version string }

var formats = map[string]func([]byte) (*Graph, error){
	"package-lock.json":   readNPM,
	"npm-shrinkwrap.json": readNPM,
	"pnpm-lock.yaml":      readPNPM,
	"uv.lock":             readUV,
	"Cargo.lock":          readCargo,
}

// Reads reports whether file is a lock file that Parse reads.
func Reads(file string) bool { return formats[path.Base(file)] != nil }

// Parse reads the lock file at file.
func Parse(file string, text []byte) (*Graph, error) {
	read := formats[path.Base(file)]
	if read == nil {
		return nil, ErrFormat
	}
	return read(text)
}

// Graph holds the locked packages and who requires them. One package version
// can be locked at several places with different dependencies, so each place is
// a node of its own.
type Graph struct {
	nodes    map[string]Package
	places   map[Package][]string
	requires map[string][]string // node to the nodes that require it
	direct   map[string][]string
}

func newGraph() *Graph {
	return &Graph{nodes: map[string]Package{}, places: map[Package][]string{}, requires: map[string][]string{}, direct: map[string][]string{}}
}

func (g *Graph) add(id string, p Package) {
	if _, ok := g.nodes[id]; !ok {
		g.nodes[id] = p
		g.places[p] = append(g.places[p], id)
	}
}

func (g *Graph) link(from, to string) { g.requires[to] = append(g.requires[to], from) }

// A project may import the same locked package under several names.
func (g *Graph) require(id, name string) {
	g.direct[id] = append(g.direct[id], name)
}

// BroughtInBy returns the project's own requirements that lead to p, p itself
// included when the project requires it. It reports false when p is not locked.
func (g *Graph) BroughtInBy(p Package) ([]Package, bool) {
	places := g.places[p]
	if len(places) == 0 {
		return nil, false
	}
	queue := slices.Clone(places)
	seen := map[string]bool{}
	found := map[Package]bool{}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		for _, name := range g.direct[id] {
			found[Package{name, g.nodes[id].Version}] = true
		}
		queue = append(queue, g.requires[id]...)
	}
	out := make([]Package, 0, len(found))
	for p := range found {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Package) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
	})
	return out, true
}

func unknown(from, to string) error {
	return fmt.Errorf("%s requires %s, which the lock file does not hold", from, to)
}
