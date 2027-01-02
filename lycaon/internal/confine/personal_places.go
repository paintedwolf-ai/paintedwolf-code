package confine

import (
	"os"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

// PersonalPlaces are the folders a person keeps their own files in. They are
// read when the boundary's file rules are first needed, and then stay as read.
// Copies share one reading.
type PersonalPlaces struct {
	reading *personalPlacesReading
}

type personalPlacesReading struct {
	once                 sync.Once
	read                 func() (closed, repositories []string)
	closed, repositories []string
}

// ReadPersonalPlaces takes the closed folders and the Git data of attached
// folders from read.
func ReadPersonalPlaces(read func() (closed, repositories []string)) PersonalPlaces {
	return PersonalPlaces{reading: &personalPlacesReading{read: read}}
}

func (p PersonalPlaces) places() (closed, repositories []string) {
	r := p.reading
	if r == nil {
		return nil, nil
	}
	r.once.Do(func() {
		closed, repositories := r.read()
		r.closed, r.repositories = normalizePathList(closed), normalizePathList(repositories)
	})
	return slices.Clone(r.closed), slices.Clone(r.repositories)
}

// Closed are the folders whose contents no program of the action reads, except
// in what the action has for its own work or was approved.
func (p PersonalPlaces) Closed() []string {
	closed, _ := p.places()
	return closed
}

// closePersonalPlaces denies reading what the closed folders hold. Everything
// else the rules open stays open there, so it runs once they are complete; the
// denial then goes before them, because each of theirs says more about a path.
// It is one rule with exceptions: a rule for file-read-data holds over any for
// file-read*, whatever their order.
func (r *FilesystemRules) closePersonalPlaces(c Confinement, writeRoots []string) {
	// The Git data of attached folders stays readable in a closed folder.
	places, repositories := c.PersonalPlaces.places()
	if len(places) == 0 {
		return
	}
	trees := slices.Concat(c.Roots, writeRoots, c.GrantedWriteRoots, c.ReadRoots, c.GrantedPaths.ReadRoots,
		repositories, c.privateWorkRoots(), []string{c.Workspaces.SessionScratch, c.Workspaces.SessionOutput})
	entries := slices.Concat(c.GrantedPaths.WriteFiles, c.GrantedPaths.ReadFiles)
	for _, rule := range r.rules {
		if rule.op != opRead || !rule.allow {
			continue
		}
		for _, m := range rule.matches {
			if m.literal != "" {
				entries = append(entries, m.literal)
			} else if m.regex == "" {
				trees = append(trees, m.subpath)
			}
		}
	}
	trees, entries = resolveEach(trees), resolveEach(entries)
	closed := fsRule{op: opReadData}
	for _, place := range resolveEach(places) {
		inPlace := func(path string) bool { return fspath.PathAtOrUnder(path, place) }
		if slices.ContainsFunc(trees, func(tree string) bool { return fspath.PathEqual(tree, place) }) {
			continue
		}
		m := fsMatch{subpath: place, layer: FloorPersonalPlace}
		for _, tree := range trees {
			if inPlace(tree) && !slices.Contains(m.except, tree) {
				m.except = append(m.except, tree)
			}
		}
		for _, entry := range entries {
			if inPlace(entry) && !slices.Contains(m.exceptEntries, entry) && !slices.ContainsFunc(m.except, func(tree string) bool { return fspath.PathAtOrUnder(entry, tree) }) {
				m.exceptEntries = append(m.exceptEntries, entry)
			}
		}
		closed.matches = append(closed.matches, m)
	}
	if len(closed.matches) == 0 {
		return
	}
	first := slices.IndexFunc(r.rules, func(rule fsRule) bool { return rule.op == opRead && rule.everywhere }) + 1
	r.rules = slices.Insert(r.rules, first, closed)
}

// opensWhole reports an approved entry that a mount can reopen. Approving a
// folder by itself does not open what it holds.
func opensWhole(entry string) bool {
	info, err := os.Stat(entry)
	return err != nil || !info.IsDir()
}
