package graph

import (
	"path"
	"strings"
)

const publicReach = "pub"

// A visibility modifier restricts the name to a module and its descendants.
// Keep its path relative until the complete project establishes the crate.
func (u *unit) crateReach(i int) string {
	for c := u.first[i]; c > 0; c = u.next[c] {
		if u.nodes[c].Kind != "visibility_modifier" {
			continue
		}
		if u.nodes[c].Damage != 0 {
			return ""
		}
		s := strings.TrimSpace(u.raw(c))
		if s == "pub" {
			return publicReach
		}
		_, rest, ok := strings.Cut(s, "(")
		if !ok || !strings.HasSuffix(rest, ")") {
			return ""
		}
		parts := strings.Fields(strings.TrimSuffix(rest, ")"))
		if len(parts) > 0 && parts[0] == "in" {
			parts = parts[1:]
		}
		return strings.ReplaceAll(strings.Join(parts, ""), "::", "/")
	}
	return "self"
}

func (u *unit) useReach(i int) string {
	if u.nodes[i].Kind != "use_declaration" {
		i = u.ancestor(i, "use_declaration")
	}
	if i >= 0 {
		for c := u.first[i]; c > 0; c = u.next[c] {
			if u.nodes[c].Kind == "visibility_modifier" {
				return u.crateReach(i)
			}
		}
	}
	return ""
}

type cratePlace struct {
	root, entry, module string
}

func (a *analysis) crateOf(f File) cratePlace { return a.layout.crateOf(f) }
func (s *Stored) crateOf(f File) cratePlace   { return s.layout.crateOf(f) }

func (l sourceLayout) crateOf(f File) cratePlace {
	root := strings.Join(l.crateRoot(f), "/")
	if l.startsCrate(f) {
		return cratePlace{root: root, entry: f.Path}
	}
	name := strings.TrimSuffix(f.Path, path.Ext(f.Path))
	name = strings.TrimPrefix(name, root+"/")
	if name == "mod" {
		name = ""
	}
	return cratePlace{root: root, entry: l.crateEntry(f), module: strings.TrimSuffix(name, "/mod")}
}

func (w *exportSearch) sees(file, reach string) bool {
	if reach == publicReach {
		return true
	}
	if reach == "" || w.caller == "" || !has(crateLanguages, w.lang) {
		return false
	}
	origin := w.origins.crateOf(File{Path: file, Lang: w.lang})
	from := w.origins.crateOf(File{Path: w.caller, Lang: w.lang})
	if from.root != origin.root || from.entry != origin.entry {
		return false
	}
	scope := origin.module
	under := func(module, parent string) bool {
		return parent == "" || module == parent || strings.HasPrefix(module, parent+"/")
	}
	switch {
	case reach == "crate":
		return true
	case strings.HasPrefix(reach, "crate/"):
		scope = strings.TrimPrefix(reach, "crate/")
	case reach == "self":
	default:
		for _, step := range strings.Split(reach, "/") {
			if step != "super" || scope == "" {
				return false
			}
			scope = path.Dir(scope)
			if scope == "." {
				scope = ""
			}
		}
	}
	return under(origin.module, scope) && under(from.module, scope)
}
