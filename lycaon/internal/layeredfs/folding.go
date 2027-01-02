package layeredfs

import (
	"path"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// NameFolding is how a root's source filesystem compares names. A folding source treats every
// spelling that folds to the same key as one name and keeps the spelling it was given.
type NameFolding struct {
	// Case means names differing only by letter case are one name.
	Case bool `json:"case,omitempty"`
	// Unicode means composed and decomposed forms of a name are one name.
	Unicode bool `json:"unicode,omitempty"`
}

// Folds reports whether any two different spellings can name one entry.
func (f NameFolding) Folds() bool { return f.Case || f.Unicode }

var caseFolder = cases.Fold()

// key is the form every spelling of one name shares under f.
func (f NameFolding) key(name string) string {
	if f.Unicode {
		name = norm.NFC.String(name)
	}
	if f.Case {
		name = caseFolder.String(name)
	}
	return name
}

// ProbeNameFolding is what the filesystem holding dir says of how it compares names. No answer reads
// as exact; KnownNameFolding tells the two apart.
func ProbeNameFolding(dir string) NameFolding {
	folding, _ := KnownNameFolding(dir)
	return folding
}

// Respell gives another spelling that f takes for name, if there is one.
func (f NameFolding) Respell(name string) (string, bool) {
	other := name
	if f.Unicode {
		if other = norm.NFD.String(name); other == name {
			other = norm.NFC.String(name)
		}
	}
	if f.Case {
		if upper := strings.ToUpper(other); upper != other {
			other = upper
		} else {
			other = strings.ToLower(other)
		}
	}
	return other, other != name && f.key(other) == f.key(name)
}

// RelKey folds every component of a clean path, root-relative or absolute, according to f.
func (f NameFolding) RelKey(rel string) string {
	return f.relKey(rel)
}

// relKey folds every component of a root-relative path.
func (f NameFolding) relKey(rel string) string {
	if !f.Folds() || rel == "." {
		return rel
	}
	names := strings.Split(rel, "/")
	for i, name := range names {
		names[i] = f.key(name)
	}
	return strings.Join(names, "/")
}

// spellingIndex finds the stored spelling of a private path from any spelling that folds to it. Only
// folding roots have one.
type spellingIndex map[QualifiedPath]map[string]struct{}

func (s spellingIndex) add(key QualifiedPath, rel string) {
	set := s[key]
	if set == nil {
		set = map[string]struct{}{}
		s[key] = set
	}
	set[rel] = struct{}{}
}

func (s spellingIndex) remove(key QualifiedPath, rel string) {
	set := s[key]
	delete(set, rel)
	if len(set) == 0 {
		delete(s, key)
	}
}

func (s *viewState) folding(rootID string) NameFolding {
	return s.foldings[rootID]
}

// foldings is how each root compares names.
func (rt *rootTable) foldings() map[string]NameFolding {
	out := make(map[string]NameFolding, len(rt.byID))
	for id, spec := range rt.byID {
		out[id] = spec.Folding
	}
	return out
}

func (s *viewState) spellingKey(qpath QualifiedPath) (QualifiedPath, bool) {
	folding := s.folding(qpath.RootID)
	if !folding.Folds() {
		return QualifiedPath{}, false
	}
	return QualifiedPath{RootID: qpath.RootID, Rel: folding.relKey(qpath.Rel)}, true
}

// indexPath records qpath as a private path or deletion; unindexPath forgets it once neither holds.
// Every change to pathIndex and deletedPaths goes through these, so the spelling index never drifts.
func (s *viewState) indexPath(qpath QualifiedPath) {
	if key, ok := s.spellingKey(qpath); ok {
		s.spellings.add(key, qpath.Rel)
	}
}

func (s *viewState) unindexPath(qpath QualifiedPath) {
	if _, live := s.pathIndex[qpath]; live {
		return
	}
	if _, deleted := s.deletedPaths[qpath]; deleted {
		return
	}
	if key, ok := s.spellingKey(qpath); ok {
		s.spellings.remove(key, qpath.Rel)
	}
}

func (s *viewState) setPrivatePath(qpath QualifiedPath, nid NodeID) {
	if previous, ok := s.pathIndex[qpath]; ok {
		s.noteNode(previous)
	}
	s.pathIndex[qpath] = nid
	s.indexPath(qpath)
	s.notePath(qpath)
}

func (s *viewState) dropPrivatePath(qpath QualifiedPath) {
	s.notePath(qpath)
	delete(s.pathIndex, qpath)
	s.unindexPath(qpath)
}

func (s *viewState) markDeleted(qpath QualifiedPath, state deletedState) {
	s.deletedPaths[qpath] = state
	s.indexPath(qpath)
	s.notePath(qpath)
}

func (s *viewState) unmarkDeleted(qpath QualifiedPath) {
	delete(s.deletedPaths, qpath)
	s.unindexPath(qpath)
	s.notePath(qpath)
}

// rebuildSpellings indexes every private path and deletion, after state is loaded whole.
func (s *viewState) rebuildSpellings() {
	s.spellings = spellingIndex{}
	for qpath := range s.pathIndex {
		s.indexPath(qpath)
	}
	for qpath := range s.deletedPaths {
		s.indexPath(qpath)
	}
}

// storedSpelling is the spelling the view holds for qpath: the live private path first, then a
// deletion, under any spelling the root folds to the same name. With neither, qpath stands as given.
func (s *viewState) storedSpelling(qpath QualifiedPath) QualifiedPath {
	stored, _ := s.heldSpelling(qpath)
	return stored
}

// heldSpelling is storedSpelling, and whether the view holds the name at all.
func (s *viewState) heldSpelling(qpath QualifiedPath) (stored QualifiedPath, held bool) {
	if _, ok := s.pathIndex[qpath]; ok {
		return qpath, true
	}
	_, deletedHere := s.deletedPaths[qpath]
	key, ok := s.spellingKey(qpath)
	if !ok {
		return qpath, deletedHere
	}
	deleted := qpath
	for rel := range s.spellings[key] {
		candidate := QualifiedPath{RootID: qpath.RootID, Rel: rel}
		if _, live := s.pathIndex[candidate]; live {
			return candidate, true
		}
		if held = true; !deletedHere {
			deleted = candidate
		}
	}
	return deleted, held || deletedHere
}

// rootNames are the spellings that one root of a view holds.
type rootNames struct {
	core     *Core
	rootID   string
	folding  NameFolding
	provider LowerProvider
}

func (c *Core) namesOf(rootID string) rootNames {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return rootNames{core: c, rootID: rootID, folding: c.state.folding(rootID), provider: c.roots.providers[rootID]}
}

// canonical is the spelling a mutation records for rel on a folding root: each component
// takes the private spelling the view already holds or, failing that, the lower tree's, so one name
// never becomes two entries. A component found in neither keeps the spelling given.
func (n rootNames) canonical(rel string) string {
	if !n.folding.Folds() || rel == "." {
		return rel
	}
	parent := "."
	for _, name := range strings.Split(rel, "/") {
		next := QualifiedPath{RootID: n.rootID, Rel: joinRel(parent, name)}
		n.core.mu.RLock()
		stored, held := n.core.state.heldSpelling(next)
		n.core.mu.RUnlock()
		if held {
			parent = stored.Rel
			continue
		}
		if n.provider != nil {
			if lowerName, ok := lowerSpellingIn(n.provider, parent, name, n.folding); ok {
				name = lowerName
			}
		}
		parent = joinRel(parent, name)
	}
	return parent
}

// lower is a missing path's last component under the spelling its lower directory holds,
// on a folding root.
func (n rootNames) lower(rel string) (string, bool) {
	if !n.folding.Folds() || n.provider == nil || rel == "." {
		return "", false
	}
	dir, name := path.Split(rel)
	dir = path.Clean(dir)
	if dir == "" {
		dir = "."
	}
	lower, ok := lowerSpellingIn(n.provider, dir, name, n.folding)
	if !ok || lower == name {
		return "", false
	}
	return joinRel(dir, lower), true
}

func lowerSpellingIn(provider LowerProvider, dir, name string, folding NameFolding) (string, bool) {
	entries, err := provider.ReadDir(dir)
	if err != nil {
		return "", false
	}
	want := folding.key(name)
	for _, entry := range entries {
		if entry.Name == name {
			return name, true
		}
	}
	for _, entry := range entries {
		if folding.key(entry.Name) == want {
			return entry.Name, true
		}
	}
	return "", false
}

// NameFolding is how the root rootID compares names.
func (c *Core) NameFolding(rootID string) NameFolding {
	return c.state.folding(rootID)
}
