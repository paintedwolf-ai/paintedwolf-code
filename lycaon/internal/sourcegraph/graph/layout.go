package graph

import (
	"path"
	"slices"
	"strings"
)

// layoutMarkers names, per language, the files whose presence makes their
// directory a package or crate root.
var layoutMarkers = map[string][]string{
	"python": {"__init__.py"},
	"rust":   {"lib.rs", "main.rs"},
	"cairo":  {"lib.cairo"},
}

type layoutRoot struct{ lang, dir string }

// sourceLayout holds what an inventory's files say about the names of its
// modules: the marked directories and the manifests. Names depend on files
// other than the one being named, so every analysis of an inventory takes
// them from the same layout.
type sourceLayout struct {
	marks  map[layoutRoot]bool
	golang goModules
	web    webLayout
	rows   *packageRows
	// unread gives the reason why a manifest could not be used.
	unread map[string]string
}

func layoutOf(files []File) sourceLayout {
	unread := map[string]string{}
	rows := &packageRows{}
	l := sourceLayout{marks: map[layoutRoot]bool{}, golang: newGoModules(rows, unread), web: newWebLayout(rows, unread), rows: rows, unread: unread}
	for _, f := range files {
		l.mark(f)
	}
	return l
}

func (l sourceLayout) mark(f File) {
	dir := path.Dir(f.Path)
	base := path.Base(f.Path)
	for _, marker := range layoutMarkers[f.Lang] {
		if base == marker {
			l.marks[layoutRoot{f.Lang, dir}] = true
		}
	}
	// Every file directly in src/bin is the root of its own binary crate,
	// whose modules are named from that directory.
	if f.Lang == "rust" && path.Base(dir) == "bin" && path.Base(path.Dir(dir)) == "src" {
		l.marks[layoutRoot{f.Lang, dir}] = true
	}
	if path.Join(path.Base(dir), base) == goVendored {
		l.golang.vendors[path.Dir(dir)] = true
	}
	l.web.mark(f)
}

// markersAbove lists the paths outside f that can decide its names and, with
// bindings, those of its imports. A Python package at the attached root has no
// name of its own.
func markersAbove(f File, bindings bool) []string {
	var out []string
	for dir := path.Dir(f.Path); ; dir = path.Dir(dir) {
		if dir == "." && f.Lang == "python" {
			return out
		}
		for _, marker := range slices.Concat(layoutMarkers[f.Lang], manifestsOf(f.Lang, bindings)) {
			if p := path.Join(dir, marker); p != f.Path {
				out = append(out, p)
			}
		}
		if dir == "." {
			return out
		}
	}
}

// pythonRoot is the directory a Python module is imported from: the parent of
// its highest enclosing regular package. It is empty at the attached root.
func (l sourceLayout) pythonRoot(f File) string {
	if f.Lang != "python" {
		return ""
	}
	top := ""
	for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
		if l.marks[layoutRoot{f.Lang, dir}] {
			top = dir
		}
	}
	if top == "" || path.Dir(top) == "." {
		return ""
	}
	return path.Dir(top)
}

// moduleNames lists the names a file is importable under, the name it is
// imported under first. A Python module beneath a regular package is named
// from its import root; directories without __init__.py below that package
// are namespace portions. The path from the attached root stays importable.
func (l sourceLayout) moduleNames(f File) []string {
	whole := moduleName(f)
	root := l.pythonRoot(f)
	if root == "" {
		return []string{whole}
	}
	return []string{dotted(f, strings.TrimPrefix(f.Path, root+"/")), whole}
}

// moduleKeys lists the names that imports find a file by.
func (l sourceLayout) moduleKeys(f File) []string {
	if has(webLanguages, f.Lang) {
		return []string{webModule(f)}
	}
	return l.moduleNames(f)
}

// crateRoot is the directory, as path segments, that crate:: names for a Rust
// or Cairo file. Without a crate entry file it is the nearest src directory.
func (l sourceLayout) crateRoot(f File) []string {
	dir := path.Dir(f.Path)
	for cur := dir; ; cur = path.Dir(cur) {
		if l.marks[layoutRoot{f.Lang, cur}] {
			if cur == "." {
				return nil
			}
			return strings.Split(cur, "/")
		}
		if cur == "." {
			break
		}
	}
	for cur := dir; cur != "."; cur = path.Dir(cur) {
		if path.Base(cur) == "src" {
			return strings.Split(cur, "/")
		}
	}
	return nil
}
