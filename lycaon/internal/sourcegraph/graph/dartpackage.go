package graph

import (
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// dartPackage is what one pubspec.yaml says about package: imports.
type dartPackage struct {
	Name         string
	Workspace    []string
	Dependencies map[string]any
	Development  map[string]any `yaml:"dev_dependencies"`
	Overrides    map[string]any `yaml:"dependency_overrides"`
}

// dartLayout maps package: imports to the lib directories of an inventory's
// packages, as pub does. Packages are held by directory.
type dartLayout struct {
	packages map[string]*dartPackage
	unread   map[string]string
}

func (l dartLayout) read(name string, data []byte) bool {
	var p dartPackage
	if yaml.Unmarshal(data, &p) != nil {
		return false
	}
	l.packages[path.Dir(name)] = &p
	return true
}

// dartModule is the module that a directive in the file from names.
func dartModule(from, uri string) string {
	if strings.Contains(uri, ":") {
		return uri
	}
	trimmed, ok := strings.CutSuffix(uri, ".dart")
	if !ok || trimmed == "" || strings.HasSuffix(trimmed, "/") || strings.ContainsAny(uri, "?#") {
		return ""
	}
	joined, ok := within(path.Dir(from), trimmed)
	if !ok || joined == "." {
		return ""
	}
	return strings.ReplaceAll(joined, "/", ".")
}

func (l dartLayout) locate(from, written string) importTarget {
	inside, ok := strings.CutPrefix(written, "package:")
	if !ok {
		if strings.Contains(written, ":") {
			return importTarget{}
		}
		return importTarget{place: placeHere, name: written}
	}
	name, file, _ := strings.Cut(inside, "/")
	at, ok := nearest(path.Dir(from), func(d string) bool {
		return l.packages[d] != nil || l.unread[path.Join(d, "pubspec.yaml")] != ""
	})
	if !ok {
		return importTarget{place: placeNoModule}
	}
	if l.packages[at] == nil {
		return importTarget{place: placeUnread, name: path.Join(at, "pubspec.yaml")}
	}
	dir, ok := l.directory(at, name)
	if !ok {
		return importTarget{}
	}
	return importTarget{place: placeHere, name: dartModule(path.Join(dir, "pubspec.yaml"), path.Join("lib", file))}
}

// directory finds the package that name means to the package in at.
func (l dartLayout) directory(at, name string) (string, bool) {
	own := l.packages[at]
	if own.Name == name {
		return at, true
	}
	asked := false
	for _, list := range []map[string]any{own.Overrides, own.Dependencies, own.Development} {
		spec, ok := list[name]
		asked = asked || ok
		if from, isMap := spec.(map[string]any); isMap {
			if local, isPath := from["path"].(string); isPath {
				return within(at, local)
			}
		}
	}
	if !asked {
		return "", false
	}
	found := ""
	nearest(at, func(root string) bool {
		p := l.packages[root]
		if p == nil || len(p.Workspace) == 0 {
			return false
		}
		members := make([]string, 0, len(p.Workspace)+1)
		for _, m := range append(slices.Clone(p.Workspace), ".") {
			if dir, ok := within(root, m); ok {
				members = append(members, dir)
			}
		}
		if !slices.Contains(members, at) {
			return false
		}
		for _, dir := range members {
			if m := l.packages[dir]; m != nil && m.Name == name {
				found = dir
			}
		}
		return true
	})
	return found, found != ""
}

// dartExport passes on what an export directive names.
func dartExport(d *document, i int) {
	u := d.unit
	children := u.children(i)
	if len(children) == 0 {
		return
	}
	module := dartModule(u.file.Path, u.name(children[0]))
	importRow(d, i, module, "", "")
	if len(children) == 1 {
		d.links.stars = append(d.links.stars, module)
		return
	}
	for _, c := range children[1:] {
		if !strings.HasPrefix(u.raw(c), "show") {
			d.gap(i, "imports", "unsupported_import")
			return
		}
		for _, n := range u.children(c) {
			d.links.forward(d.owner[n], u.name(n), imported{node: n, nameNode: n, module: module, name: u.name(n)})
		}
	}
}
