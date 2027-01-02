package graph

import (
	"context"
	"maps"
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
	"swift":  {"Package.swift"},
}

type layoutRoot struct{ lang, dir string }

// sourceLayout holds what an inventory's files say about the names of its
// modules: the marked directories and the manifests. Names depend on files
// other than the one being named, so every analysis of an inventory takes
// them from the same layout.
type sourceLayout struct {
	unknown map[string]bool
	marks   map[layoutRoot]bool
	golang  goModules
	web     webLayout
	crates  crateLayout
	dart    dartLayout
	// entries holds the file a crate starts from, for the marked directories.
	entries map[layoutRoot]string
	rows    *packageRows
	// stubs holds the Python stub files. Those with a source file beside them
	// are true.
	stubs map[string]bool
	// unread gives the reason why a manifest could not be used.
	unread map[string]string
}

func layoutOf(files []File) sourceLayout {
	unread := map[string]string{}
	rows := &packageRows{}
	l := sourceLayout{marks: map[layoutRoot]bool{}, golang: newGoModules(rows, unread), web: newWebLayout(rows, unread), crates: newCrateLayout(rows, unread), dart: dartLayout{map[string]*dartPackage{}, unread}, entries: map[layoutRoot]string{}, rows: rows, stubs: map[string]bool{}, unread: unread}
	for _, f := range files {
		l.mark(f)
		if isStub(f) {
			l.stubs[f.Path] = false
		}
	}
	for _, f := range files {
		if _, described := l.stubs[f.Path+"i"]; described {
			l.stubs[f.Path+"i"] = true
		}
	}
	return l
}

func isStub(f File) bool { return f.Lang == "python" && path.Ext(f.Path) == ".pyi" }

func (l sourceLayout) mark(f File) {
	dir := path.Dir(f.Path)
	base := path.Base(f.Path)
	for _, marker := range layoutMarkers[f.Lang] {
		if base == marker {
			at := layoutRoot{f.Lang, dir}
			l.marks[at] = true
			// Modules beside both belong to the library.
			if l.entries[at] == "" || base == "lib.rs" {
				l.entries[at] = f.Path
			}
		}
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
	if isStub(f) {
		out = append(out, strings.TrimSuffix(f.Path, "i"))
	}
	for dir := path.Dir(f.Path); ; dir = path.Dir(dir) {
		if f.Lang == "python" {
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

// swiftTarget is the module that a Swift file belongs to: the target of a
// package whose files are in the directory that Swift Package Manager gives it.
// It is empty where a manifest or an Xcode project says it in code.
func (l sourceLayout) swiftTarget(file string) string {
	root, ok := nearest(path.Dir(file), func(d string) bool { return l.marks[layoutRoot{"swift", d}] })
	if !ok {
		return ""
	}
	if root != "." {
		file = strings.TrimPrefix(file, root+"/")
	}
	parts := strings.Split(file, "/")
	if len(parts) < 3 || !has("Sources Source src srcs Tests", parts[0]) {
		return ""
	}
	return parts[1]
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

// moduleKeys lists the names that imports find a file by. A program that runs
// loads the source and never the stub beside it.
func (l sourceLayout) moduleKeys(f File) []string {
	if has(webLanguages, f.Lang) {
		return []string{webModule(f)}
	}
	if l.stubs[f.Path] {
		return nil
	}
	keys := l.moduleNames(f)
	if f.Lang == "python" {
		base := strings.TrimSuffix(f.Path, path.Ext(f.Path))
		keys = append(keys, "/"+strings.TrimSuffix(base, "/__init__"))
	}
	return keys
}

// crateRoot is the directory, as path segments, that crate:: names for a Rust
// or Cairo file. Without a crate entry file it is the nearest src directory.
func (l sourceLayout) crateRoot(f File) []string {
	dir := path.Dir(f.Path)
	for cur := dir; ; cur = path.Dir(cur) {
		if l.marks[layoutRoot{f.Lang, cur}] || f.Lang == "rust" && l.crateDirectory(cur) {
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

// Directory membership may be unknown even when the source file itself is listed.
func (s *Source) pythonLayout(ctx context.Context, l *sourceLayout, files []File) error {
	dirs := map[string]bool{}
	for _, f := range files {
		if f.Lang == "python" {
			for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
				dirs[dir] = true
			}
		}
	}
	l.unknown = map[string]bool{}
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		state := s.markers[dir]
		if state == PackageMarkerUnknown {
			var err error
			state, err = s.view.PythonPackageMarker(ctx, dir)
			if err != nil {
				return err
			}
			if s.loaded {
				if s.markers == nil {
					s.markers = map[string]PackageMarker{}
				}
				s.markers[dir] = state
			}
		}
		l.marks[layoutRoot{"python", dir}] = state == PackageMarkerPresent
		l.unknown[dir] = state == PackageMarkerUnknown
	}
	return nil
}

func (l sourceLayout) unknownPackage(f File) bool {
	if f.Lang == "python" {
		for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if l.unknown[dir] {
				return true
			}
		}
	}
	return false
}
