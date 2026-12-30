package graph

import (
	"cmp"
	"path"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/lycaon/lycaon/internal/ecosystem"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// crateLanguages name modules by paths of :: below a crate.
const crateLanguages = "rust cairo"

// cratePackage is what one Cargo.toml or Scarb.toml says about paths.
type cratePackage struct {
	// lib is the name other crates use for the library, and libFile its file.
	lib, libFile string
	// fromRoot marks the 2015 edition, whose use paths start at the crate.
	fromRoot bool
	deps     map[string]crateDependency
}

// crateDependency is a crate that paths can begin with.
type crateDependency struct {
	// dir is the directory of a crate taken from this inventory.
	dir string
	// name is the package, which the manifest can give another name.
	name string
	row  string
	// inherited names the entry of the workspace that has the rest.
	inherited string
}

// crateLayout maps the first name of a path to a crate of one inventory, as
// Cargo and Scarb do. Packages and workspaces are held by directory.
type crateLayout struct {
	packages   map[layoutRoot]*cratePackage
	workspaces map[layoutRoot]*crateWorkspace
	rows       *packageRows
	unread     map[string]string
}

type crateWorkspace struct {
	deps    map[string]crateDependency
	edition string
}

func newCrateLayout(rows *packageRows, unread map[string]string) crateLayout {
	return crateLayout{map[layoutRoot]*cratePackage{}, map[layoutRoot]*crateWorkspace{}, rows, unread}
}

// crateManifests are the manifest names, per language.
var crateManifests = map[string]string{"rust": "Cargo.toml", "cairo": "Scarb.toml"}

type crateManifest struct {
	Package *struct {
		Name, Version, Edition any
	}
	Lib       struct{ Name, Path string }
	Workspace *struct {
		Package      struct{ Edition string }
		Dependencies map[string]any
	}
	Dependencies      map[string]any
	DevDependencies   map[string]any `toml:"dev-dependencies"`
	BuildDependencies map[string]any `toml:"build-dependencies"`
	Target            map[string]struct {
		Dependencies      map[string]any
		DevDependencies   map[string]any `toml:"dev-dependencies"`
		BuildDependencies map[string]any `toml:"build-dependencies"`
	}
}

func (c crateLayout) read(lang, name string, data []byte) bool {
	var m crateManifest
	if toml.Unmarshal(data, &m) != nil {
		return false
	}
	at := layoutRoot{lang, path.Dir(name)}
	system := ecosystem.Crates
	if lang == "cairo" {
		system = ecosystem.Scarb
	}
	lines := tomlLines(data)
	add := func(to map[string]crateDependency, section string, from map[string]any) {
		for key, value := range from {
			row := packageRow{path: name, line: lines[section+"."+key], ecosystem: system, name: key}
			var dep crateDependency
			switch v := value.(type) {
			case string:
				row.version = v
			case map[string]any:
				row.version, _ = v["version"].(string)
				if renamed, ok := v["package"].(string); ok {
					row.name = renamed
				}
				if local, ok := v["path"].(string); ok {
					dep.dir, _ = within(at.dir, local)
				}
				if v["workspace"] == true {
					dep.inherited = key
				}
			}
			row.local, dep.name = dep.dir, row.name
			dep.row = c.rows.add(row)
			if have, ok := to[crateName(key)]; !ok || have.dir == "" {
				to[crateName(key)] = dep
			}
		}
	}
	if w := m.Workspace; w != nil {
		workspace := &crateWorkspace{deps: map[string]crateDependency{}, edition: w.Package.Edition}
		add(workspace.deps, "workspace.dependencies", w.Dependencies)
		c.workspaces[at] = workspace
	}
	if m.Package == nil {
		return true
	}
	own, _ := m.Package.Name.(string)
	version, _ := m.Package.Version.(string)
	c.rows.add(packageRow{path: name, line: lines["package.name"], declares: true, ecosystem: system, name: own, version: version})
	p := &cratePackage{lib: crateName(own), deps: map[string]crateDependency{}}
	if m.Lib.Name != "" {
		p.lib = m.Lib.Name
	}
	source := m.Lib.Path
	if source == "" || lang == "cairo" {
		source = "src/lib" + map[string]string{"rust": ".rs", "cairo": ".cairo"}[lang]
	}
	p.libFile, _ = within(at.dir, source)
	edition, _ := m.Package.Edition.(string)
	p.fromRoot = lang == "rust" && m.Package.Edition == nil || edition == "2015"
	add(p.deps, "dependencies", m.Dependencies)
	add(p.deps, "dev-dependencies", m.DevDependencies)
	add(p.deps, "build-dependencies", m.BuildDependencies)
	for platform, t := range m.Target {
		add(p.deps, "target."+platform+".dependencies", t.Dependencies)
		add(p.deps, "target."+platform+".dev-dependencies", t.DevDependencies)
		add(p.deps, "target."+platform+".build-dependencies", t.BuildDependencies)
	}
	c.packages[at] = p
	return true
}

// crateName is how paths write the name of a package.
func crateName(name string) string { return strings.ReplaceAll(name, "-", "_") }

// tomlLines gives the line of each key that starts one, under its table.
func tomlLines(data []byte) map[string]int {
	plain := func(key string) string {
		return strings.Map(func(r rune) rune {
			if strings.ContainsRune("\"' \t", r) {
				return -1
			}
			return r
		}, key)
	}
	out := map[string]int{}
	table := ""
	line := 0
	for text := range strings.Lines(string(data)) {
		line++
		text = strings.TrimSpace(text)
		if strings.HasPrefix(text, "[") {
			header, _, _ := strings.Cut(strings.TrimLeft(text, "["), "]")
			table = plain(header)
			out[table] = line
			continue
		}
		key, _, ok := strings.Cut(text, "=")
		if !ok || strings.HasPrefix(text, "#") {
			continue
		}
		key = plain(key)
		for _, name := range []string{key, strings.TrimSuffix(key, ".workspace")} {
			if _, have := out[table+"."+name]; !have {
				out[table+"."+name] = line
			}
		}
	}
	return out
}

func (c crateLayout) nearest(lang, dir string) (layoutRoot, bool) {
	found, ok := nearest(dir, func(d string) bool {
		return c.packages[layoutRoot{lang, d}] != nil || c.unread[path.Join(d, crateManifests[lang])] != ""
	})
	return layoutRoot{lang, found}, ok
}

// settle takes from each workspace what its members leave to it.
func (c crateLayout) settle() {
	for at, p := range c.packages {
		_, _ = nearest(at.dir, func(d string) bool {
			w := c.workspaces[layoutRoot{at.lang, d}]
			if w == nil {
				return false
			}
			for name, dep := range p.deps {
				if dep.inherited != "" {
					from := w.deps[crateName(dep.inherited)]
					dep.dir, dep.name = from.dir, cmp.Or(from.name, dep.name)
					p.deps[name] = dep
				}
			}
			return true
		})
	}
}

// locateCrate finds the module that a path names in a crate's file. The path
// starts with crate, or with a name as the file writes it.
func (l sourceLayout) locateCrate(lang, from, written string) importTarget {
	f := File{Path: from, Lang: lang}
	segs := strings.Split(written, ".")
	root := l.crateRoot(f)
	if segs[0] == "crate" {
		name := l.crateModule(f, root, segs[1:])
		return importTarget{place: placeHere, name: name, module: name}
	}
	at, ok := l.crates.nearest(lang, path.Dir(from))
	if ok && l.crates.packages[at] == nil {
		return importTarget{place: placeUnread, name: path.Join(at.dir, crateManifests[lang])}
	}
	if !ok {
		// Without a manifest, a bare crate name says nothing about a
		// file of that name. Explicit module paths are handled above.
		return importTarget{}
	}
	p := l.crates.packages[at]
	if dep, ok := p.deps[segs[0]]; ok {
		module := strings.Join(append([]string{crateName(dep.name)}, segs[1:]...), ".")
		if to := l.crates.packages[layoutRoot{lang, dep.dir}]; to != nil && dep.dir != "" {
			return importTarget{place: placeHere, name: libraryModule(to, lang, segs[1:]), requirement: dep.row, module: module}
		}
		return importTarget{requirement: dep.row, module: module}
	}
	if segs[0] == p.lib && !withinCrate(from, p.libFile) {
		return importTarget{place: placeHere, name: libraryModule(p, lang, segs[1:])}
	}
	if has("std core alloc proc_macro test starknet", segs[0]) {
		return importTarget{}
	}
	base := root
	if !p.fromRoot && !l.startsCrate(f) {
		base = strings.Split(moduleName(f), ".")
	}
	return importTarget{place: placeHere, name: l.crateModule(f, base, segs)}
}

// withinCrate reports whether a file can be a module of the library. The other
// targets of a package are crates of their own.
func withinCrate(file, libFile string) bool {
	dir := path.Dir(libFile)
	return file == libFile || path.Base(file) != "main.rs" && strings.HasPrefix(file, dir+"/") && !strings.HasPrefix(file, dir+"/bin/")
}

func libraryModule(p *cratePackage, lang string, rest []string) string {
	if len(rest) == 0 {
		return moduleName(File{Path: p.libFile, Lang: lang})
	}
	return strings.Join(append(dirSegments(path.Dir(p.libFile)), rest...), ".")
}

func dirSegments(dir string) []string {
	if dir == "." {
		return nil
	}
	return strings.Split(dir, "/")
}

// crateModule names the module at rest below base. The crate itself is the
// module of its entry file.
func (l sourceLayout) crateModule(f File, base, rest []string) string {
	if len(rest) > 0 {
		return strings.Join(slices.Concat(base, rest), ".")
	}
	entry := l.crateEntry(f)
	if l.startsCrate(f) || entry == "" {
		return moduleName(f)
	}
	return moduleName(File{Path: entry, Lang: f.Lang})
}

// crateEntry is the file that a module file's crate starts from.
func (l sourceLayout) crateEntry(f File) string {
	return l.entries[layoutRoot{f.Lang, path.Join(append([]string{"."}, l.crateRoot(f)...)...)}]
}

// startsCrate reports whether a file is where a crate starts. Cargo makes one
// of each file directly in src/bin, tests, examples and benches.
func (l sourceLayout) startsCrate(f File) bool {
	return isCrateEntry(f) || f.Lang == "rust" && l.crateDirectory(path.Dir(f.Path))
}

// isCrateEntry reports the file name that a crate starts from where its
// manifest names no other.
func isCrateEntry(f File) bool {
	return slices.Contains(layoutMarkers[f.Lang], path.Base(f.Path))
}

// crateDirectory reports a directory whose files are Rust crates of their own.
func (l sourceLayout) crateDirectory(dir string) bool {
	above := path.Dir(dir)
	if path.Base(dir) == "bin" {
		return path.Base(above) == "src"
	}
	return has("tests examples benches", path.Base(dir)) && l.crates.packages[layoutRoot{"rust", above}] != nil
}

// useTree binds what a use declaration, or a part of one in braces, brings in.
// The path before it is given by prefix.
func useCrateTree(d *document, i, j int, prefix string) {
	u := d.unit
	join := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + "::" + name
	}
	alias := ""
	switch u.nodes[j].Kind {
	case "use_wildcard":
		if of := u.first[j]; of > 0 && join(u.raw(of)) == "super" && u.nodes[d.owner[i]].Kind == "mod_item" {
			d.globs[d.owner[i]] = true
		}
		if d.owner[i] != 0 || !crateReexports(u, i) {
			// The names that it brings into this file alone are not looked for.
			return
		}
		if module := crateRelative(d, i, join(u.name(u.first[j]))); module != "" {
			d.links.stars = append(d.links.stars, module)
		}
		return
	case "scoped_use_list":
		if at := u.field(j, "path"); at >= 0 {
			prefix = join(u.name(at))
		}
		if list := u.field(j, "list"); list >= 0 {
			useCrateTree(d, i, list, prefix)
		}
		return
	case "use_list":
		for c := u.first[j]; c != 0; c = u.next[c] {
			useCrateTree(d, c, c, prefix)
		}
		return
	case "use_as_clause":
		alias = u.name(u.field(j, "alias"))
		j = u.field(j, "path")
	}
	if j < 0 || !has("scoped_identifier identifier self crate super", u.nodes[j].Kind) {
		d.gap(i, "imports", "unsupported_import")
		return
	}
	written := join(u.name(j))
	if u.nodes[j].Kind == "self" && prefix != "" {
		written = prefix
	}
	if !strings.Contains(written, "::") && alias == "" {
		if len(d.symbols[symbol{d.owner[i], written}]) > 0 {
			// A declaration beside it, which this gives a path.
			return
		}
		// use name; binds a crate under the name it already has.
		bindNamed(d, i, -1, written, "", written)
		return
	}
	full := crateRelative(d, i, written)
	if full == "" {
		return
	}
	cut := strings.LastIndexByte(full, '.')
	last := full[cut+1:]
	if alias == "" {
		alias = last
	}
	if cut < 0 || localModule(d, full) != nil || !d.analysis.alone && namesModuleAt(d.analysis.origins, u.file, full) {
		bindNamed(d, i, -1, full, "", alias)
		return
	}
	nameNode := j
	if u.nodes[j].Kind == "scoped_identifier" {
		nameNode = u.field(j, "name")
	}
	bindNamed(d, i, nameNode, full[:cut], last, alias)
}

// reexports reports a use declaration whose names other modules can import.
func crateReexports(u *unit, i int) bool {
	use := i
	if u.nodes[use].Kind != "use_declaration" {
		use = u.ancestor(i, "use_declaration")
	}
	return use >= 0 && strings.HasPrefix(strings.TrimSpace(u.raw(use)), "pub")
}

// crateRelative writes a path from the crate, if it starts there or at the
// module around i. It is empty for a path that leaves the crate.
func crateRelative(d *document, i int, written string) string {
	segs := strings.Split(strings.TrimPrefix(written, "::"), "::")
	if !has("self super", segs[0]) {
		if isCrateEntry(d.unit.file) && slices.ContainsFunc(d.symbols[symbol{0, segs[0]}], func(b binding) bool {
			return declaresFile(d.unit, b.index)
		}) {
			return "crate." + strings.Join(segs, ".")
		}
		return strings.Join(segs, ".")
	}
	root := d.analysis.layout.crateRoot(d.unit.file)
	var cur []string
	if !d.analysis.layout.startsCrate(d.unit.file) {
		cur = strings.Split(moduleName(d.unit.file), ".")[len(root):]
	}
	var mods []string
	for owner := d.owner[i]; owner != 0; owner = d.owner[owner] {
		if d.unit.nodes[owner].Kind == "mod_item" {
			mods = append(mods, d.definitions[owner].name)
		}
	}
	slices.Reverse(mods)
	cur = append(slices.Clone(cur), mods...)
	if segs[0] == "self" {
		segs = segs[1:]
	}
	for len(segs) > 0 && segs[0] == "super" {
		if len(cur) == 0 {
			return ""
		}
		cur, segs = cur[:len(cur)-1], segs[1:]
	}
	return strings.Join(slices.Concat([]string{"crate"}, cur, segs), ".")
}

// lookupWritten binds a call that spells out the path of its function.
func lookupCratePath(d *document, i int, target string, c *callReference) ([]decl, relation.UnresolvedCallReason) {
	full := crateRelative(d, i, strings.ReplaceAll(target, ".", "::"))
	cut := strings.LastIndexByte(full, '.')
	if cut < 0 {
		return nil, relation.ReasonUnresolvedTarget
	}
	module, name := full[:cut], full[cut+1:]
	if matched := localModule(d, module); matched != nil {
		return importedMember(d.analysis.origins, d.analysis.noteLeftOut, "rust", d.runs(i), matched, certain, "", name)
	}
	c.deferred = deferredRef{kind: deferModulePath, runs: d.runs(i), lang: d.unit.file.Lang, module: module, name: name, written: true}
	return nil, relation.ReasonUnresolvedTarget
}

// declaresFile reports a module item whose contents are in another file.
func declaresFile(u *unit, i int) bool {
	return has(crateLanguages, u.file.Lang) && u.nodes[i].Kind == "mod_item" && u.field(i, "body") < 0
}
