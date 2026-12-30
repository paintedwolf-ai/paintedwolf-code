package graph

import (
	"path"
	"slices"
	"strings"
)

// webLayout is how package managers, Node.js, bundlers and TypeScript lead an
// import specifier to a file of one inventory. Packages and workspaces are held
// by their directory, configurations by their path.
type webLayout struct {
	// files holds the webModule of every script.
	files      map[string]bool
	packages   map[string]*webPackage
	workspaces map[string][]string
	configs    map[string]*webConfig
	rows       *packageRows
	// unread is the layout's record of manifests that could not be used.
	unread map[string]string
}

func newWebLayout(rows *packageRows, unread map[string]string) webLayout {
	return webLayout{map[string]bool{}, map[string]*webPackage{}, map[string][]string{}, map[string]*webConfig{}, rows, unread}
}

func (w webLayout) mark(f File) {
	switch f.Lang {
	case "javascript", "typescript", "vue":
		w.files[webModule(f)] = true
	}
}

// webModule is the name a file is found by: its path without the extension,
// which imports may leave out. A Vue file is always imported with it.
func webModule(f File) string {
	if f.Lang == "vue" {
		return f.Path
	}
	return strings.TrimSuffix(f.Path, path.Ext(f.Path))
}

// settle records the configurations that others extend and that are not here.
func (w webLayout) settle() {
	for _, c := range w.configs {
		for _, base := range c.extends {
			if w.configs[base] == nil && w.unread[base] == "" {
				w.unread[base] = "missing_manifest"
			}
		}
	}
}

func webStem(name string) string {
	if ext := path.Ext(name); has(".js .jsx .mjs .cjs .ts .tsx .mts .cts", ext) {
		return strings.TrimSuffix(name, ext)
	}
	return name
}

func webRelative(specifier string) bool {
	return specifier == "." || specifier == ".." || strings.HasPrefix(specifier, "./") || strings.HasPrefix(specifier, "../")
}

func (w webLayout) locate(from, specifier string) importTarget {
	dir := path.Dir(from)
	var target importTarget
	target.name, target.place = w.module(dir, specifier)
	if webRelative(specifier) {
		if name, ok := within(dir, specifier); ok {
			target.module = strings.ReplaceAll(webStem(name), "/", ".")
		}
		return target
	}
	if target.place == placeUnread {
		return target
	}
	// As Node.js looks for an installed package: from the file upwards.
	name, _ := splitSpecifier(specifier)
	nearest(dir, func(d string) bool {
		if p := w.packages[d]; p != nil {
			target.requirement = p.required[name]
		}
		return target.requirement != ""
	})
	return target
}

// module finds the file that a specifier names in the scripts of dir.
func (w webLayout) module(dir, specifier string) (string, importPlace) {
	if webRelative(specifier) {
		target, ok := within(dir, specifier)
		if !ok {
			return "", placeElsewhere
		}
		if strings.HasSuffix(specifier, "/") || has(". ..", path.Base(specifier)) {
			return w.directory(target), placeHere
		}
		if found := w.file(target); found != "" {
			return found, placeHere
		}
		return webStem(target), placeHere
	}
	if specifier == "" || path.IsAbs(specifier) || strings.Contains(specifier, ":") {
		return "", placeElsewhere
	}
	own, inPackage := nearest(dir, func(d string) bool { return w.packages[d] != nil || w.unread[path.Join(d, "package.json")] != "" })
	if inPackage && w.packages[own] == nil {
		return path.Join(own, "package.json"), placeUnread
	}
	if strings.HasPrefix(specifier, "#") && inPackage {
		targets, _ := matchEntry(w.packages[own].imports, specifier)
		if len(targets) > 0 {
			return w.only(own, targets)
		}
	}
	if found, place := w.configured(dir, specifier); place != placeElsewhere {
		return found, place
	}
	if !inPackage {
		return "", placeElsewhere
	}
	name, sub := splitSpecifier(specifier)
	if target, ok := w.packageDir(own, name); ok {
		return w.entry(target, sub)
	}
	return "", placeElsewhere
}

// splitSpecifier separates the name of a package from the path in it.
func splitSpecifier(specifier string) (string, string) {
	parts := strings.SplitN(specifier, "/", 3)
	n := 1
	if strings.HasPrefix(specifier, "@") {
		n = min(2, len(parts))
	}
	return strings.Join(parts[:n], "/"), strings.Join(parts[n:], "/")
}

// packageDir is the directory of this inventory that a package name means for
// the package in own: itself, a dependency given by path, or a member of the
// same workspace.
func (w webLayout) packageDir(own, name string) (string, bool) {
	self := w.packages[own]
	if self.name == name && self.sealed {
		return own, true
	}
	if dir, ok := self.local[name]; ok {
		return dir, w.packages[dir] != nil
	}
	root, ok := nearest(own, func(d string) bool { return len(w.workspaces[d]) > 0 && (d == own || w.member(d, own)) })
	if !ok {
		return "", false
	}
	found := ""
	for dir, p := range w.packages {
		if p.name == name && w.member(root, dir) {
			if found != "" {
				return "", false
			}
			found = dir
		}
	}
	return found, found != ""
}

func (w webLayout) member(root, dir string) bool {
	rel := dir
	if root != "." {
		var ok bool
		if rel, ok = strings.CutPrefix(dir, root+"/"); !ok {
			return false
		}
	}
	in := false
	for _, pattern := range w.workspaces[root] {
		pattern, excluded := strings.CutPrefix(pattern, "!")
		if matchSegments(strings.Split(path.Clean(pattern), "/"), strings.Split(rel, "/")) {
			in = !excluded
		}
	}
	return in
}

// matchSegments matches a path against a pattern in which ** stands for any
// number of directories.
func matchSegments(pattern, name []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			for i := range len(name) + 1 {
				if matchSegments(pattern[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, err := path.Match(pattern[0], name[0]); !ok || err != nil {
			return false
		}
		pattern, name = pattern[1:], name[1:]
	}
	return len(name) == 0
}

// entry is the file that a path in a package leads to.
func (w webLayout) entry(dir, sub string) (string, importPlace) {
	p := w.packages[dir]
	if p.sealed {
		key := "."
		if sub != "" {
			key = "./" + sub
		}
		targets, _ := matchEntry(p.exports, key)
		return w.only(dir, targets)
	}
	if sub != "" {
		return w.only(dir, []string{sub})
	}
	if found, place := w.only(dir, p.mains); place == placeHere {
		return found, place
	}
	return w.only(dir, []string{"index"})
}

// only is the one file of the inventory among targets. A target that is built
// from a source file stands for its source.
func (w webLayout) only(dir string, targets []string) (string, importPlace) {
	found := ""
	for _, target := range targets {
		if strings.HasSuffix(webStem(target), ".d") {
			continue
		}
		name, ok := within(dir, target)
		if !ok {
			continue
		}
		file := w.file(name)
		if file == "" {
			file = w.file(w.source(dir, name))
		}
		if file == "" || file == found {
			continue
		}
		if found != "" {
			return "", placeElsewhere
		}
		found = file
	}
	if found == "" {
		return "", placeElsewhere
	}
	return found, placeHere
}

// source leads an output of the TypeScript compiler back to what it is
// compiled from.
func (w webLayout) source(dir, output string) string {
	configs, _ := w.applied(path.Join(dir, "tsconfig.json"))
	for _, c := range configs {
		if rest, ok := strings.CutPrefix(output, c.outDir+"/"); ok && c.outDir != "" && c.rootDir != "" {
			return path.Join(c.rootDir, rest)
		}
	}
	return ""
}

// file completes a path as an import may leave it unfinished: without the
// extension, or naming a directory.
func (w webLayout) file(name string) string {
	if name == "" {
		return ""
	}
	if stem := webStem(name); w.files[stem] {
		return stem
	}
	return w.directory(name)
}

func (w webLayout) directory(name string) string {
	if w.packages[name] != nil && len(w.packages[name].mains) > 0 {
		if found, place := w.only(name, w.packages[name].mains); place == placeHere {
			return found
		}
	}
	if index := path.Join(name, "index"); w.files[index] {
		return index
	}
	return ""
}

// configured follows paths and baseUrl of the configuration for dir.
func (w webLayout) configured(dir, specifier string) (string, importPlace) {
	for _, name := range []string{"tsconfig.json", "jsconfig.json"} {
		at, ok := nearest(dir, func(d string) bool {
			file := path.Join(d, name)
			return w.configs[file] != nil || w.unread[file] != ""
		})
		if !ok {
			continue
		}
		configs, unread := w.applied(path.Join(at, name))
		if unread != "" {
			return unread, placeUnread
		}
		found := ""
		for _, c := range configs {
			targets, base := matchEntry(c.paths, specifier)
			root := c.base
			if root == "" {
				root = c.pathsDir
			}
			file := ""
			if len(targets) > 0 {
				// The first target that exists is meant.
				for _, target := range targets {
					if target, ok := within(root, target); ok && file == "" {
						file = w.file(target)
					}
				}
			} else if c.base != "" && !base {
				file = w.file(path.Join(c.base, specifier))
			}
			if file == "" || file == found {
				continue
			}
			if found != "" {
				return "", placeElsewhere
			}
			found = file
		}
		if found != "" {
			return found, placeHere
		}
		return "", placeElsewhere
	}
	return "", placeElsewhere
}

// applied lists the configurations that can hold for the files around one:
// itself, or those it only refers to.
func (w webLayout) applied(file string) ([]*webConfig, string) {
	c, unread := w.extended(file, nil)
	if c == nil {
		return nil, unread
	}
	if c.base != "" || c.paths != nil || len(c.references) == 0 {
		return []*webConfig{c}, unread
	}
	var out []*webConfig
	for _, name := range c.references {
		r, unread := w.extended(name, nil)
		if unread != "" {
			return nil, unread
		}
		if r != nil {
			out = append(out, r)
		}
	}
	return out, ""
}

// extended merges a configuration with those it extends, whose settings it
// overrides. It names the file that could not be read.
func (w webLayout) extended(file string, seen []string) (*webConfig, string) {
	c := w.configs[file]
	if w.unread[file] != "" {
		return nil, file
	}
	if c == nil || slices.Contains(seen, file) {
		return nil, ""
	}
	merged := webConfig{references: c.references}
	set := func(from *webConfig) {
		if from.base != "" {
			merged.base = from.base
		}
		if from.paths != nil {
			merged.paths, merged.pathsDir = from.paths, from.pathsDir
		}
		if from.outDir != "" {
			merged.outDir = from.outDir
		}
		if from.rootDir != "" {
			merged.rootDir = from.rootDir
		}
	}
	for _, base := range c.extends {
		b, unread := w.extended(base, append(seen, file))
		if unread != "" {
			return nil, unread
		}
		if b != nil {
			set(b)
		}
	}
	set(c)
	return &merged, ""
}

// matchEntry finds the entry for a specifier and puts what its * stands for
// into the targets. An exact key goes first, then the longest prefix.
func matchEntry(entries []webEntry, specifier string) ([]string, bool) {
	best, rest := -1, ""
	length := -1
	for i, e := range entries {
		before, after, star := strings.Cut(e.key, "*")
		switch {
		case !star && e.key == specifier:
			return e.targets, true
		case !star || len(specifier) < len(before)+len(after) || !strings.HasPrefix(specifier, before) || !strings.HasSuffix(specifier, after):
		case len(before) > length:
			best, length, rest = i, len(before), specifier[len(before):len(specifier)-len(after)]
		}
	}
	if best < 0 {
		return nil, false
	}
	targets := make([]string, 0, len(entries[best].targets))
	for _, target := range entries[best].targets {
		targets = append(targets, strings.ReplaceAll(target, "*", rest))
	}
	return targets, true
}
