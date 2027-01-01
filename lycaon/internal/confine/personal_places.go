package confine

import (
	"os"
	"slices"
)

// PersonalPlaces are the folders a person keeps their own files in.
type PersonalPlaces struct {
	// Closed are the folders whose contents no program of the action reads,
	// except in what the action has for its own work or was approved.
	Closed []string
	// Repositories are the Git data of attached folders. They stay readable
	// where they lie in a closed folder.
	Repositories []string
}

func (p PersonalPlaces) normalized() PersonalPlaces {
	return PersonalPlaces{Closed: normalizePathList(p.Closed), Repositories: normalizePathList(p.Repositories)}
}

func (p PersonalPlaces) clone() PersonalPlaces {
	return PersonalPlaces{Closed: slices.Clone(p.Closed), Repositories: slices.Clone(p.Repositories)}
}

// closePersonalPlaces denies reading what the closed folders hold. Everything
// else the rules open stays open there, so it runs once they are complete; the
// denial then goes before them, because each of theirs says more about a path.
// It is one rule with exceptions: a rule for file-read-data holds over any for
// file-read*, whatever their order.
func (r *FilesystemRules) closePersonalPlaces(c Confinement, writeRoots []string) {
	if len(c.PersonalPlaces.Closed) == 0 {
		return
	}
	trees := slices.Concat(c.Roots, writeRoots, c.GrantedWriteRoots, c.ReadRoots, c.GrantedPaths.ReadRoots,
		c.PersonalPlaces.Repositories, c.privateWorkRoots(), []string{c.Workspaces.SessionScratch, c.Workspaces.SessionOutput})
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
	for _, place := range resolveEach(c.PersonalPlaces.Closed) {
		inPlace := func(path string) bool { return PathAtOrUnder(path, place) }
		if slices.ContainsFunc(trees, func(tree string) bool { return PathEqual(tree, place) }) {
			continue
		}
		m := fsMatch{subpath: place, layer: FloorPersonalPlace}
		for _, tree := range trees {
			if inPlace(tree) && !slices.Contains(m.except, tree) {
				m.except = append(m.except, tree)
			}
		}
		for _, entry := range entries {
			if inPlace(entry) && !slices.Contains(m.exceptEntries, entry) && !slices.ContainsFunc(m.except, func(tree string) bool { return PathAtOrUnder(entry, tree) }) {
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
