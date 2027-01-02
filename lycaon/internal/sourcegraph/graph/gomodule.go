package graph

import (
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/ecosystem"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// goModule is what one go.mod says about import paths. Its directory is where
// the file stands.
type goModule struct {
	path     string
	replaced []goReplacement
	requires []goRequirement
}

// goRequirement is the packages row of a required module path.
type goRequirement struct{ path, row string }

// goReplacement gives a module path the directory of another module. The
// directory is empty when the module is not in this inventory.
type goReplacement struct{ path, dir string }

type goWorkspace struct {
	members  []string
	replaced []goReplacement
}

// goModules is how the go command maps import paths to the directories of one
// inventory: https://go.dev/ref/mod#resolve-pkg-mod. Every key is a directory.
type goModules struct {
	modules    map[string]*goModule
	workspaces map[string]*goWorkspace
	// vendors holds the directories that have a vendor tree.
	vendors map[string]bool
	rows    *packageRows
	// unread is the layout's record of manifests that could not be used.
	unread map[string]string
}

// goVendored is the file that makes a directory a vendor tree of the module or
// workspace above it.
const goVendored = "vendor/modules.txt"

func newGoModules(rows *packageRows, unread map[string]string) goModules {
	return goModules{modules: map[string]*goModule{}, workspaces: map[string]*goWorkspace{}, vendors: map[string]bool{}, rows: rows, unread: unread}
}

// modfile checks the major version even for unresolved revisions. Give each
// revision a path-compatible key during parsing and keep the spelling for rows.
type manifestVersions map[string]string

func (v manifestVersions) parse(name, version string) (string, error) {
	_, suffix, ok := module.SplitPathVersion(name)
	if !ok || version == "" {
		return version, nil
	}
	if module.CanonicalVersion(version) != "" {
		if err := module.CheckPathMajor(version, suffix); err != nil {
			return "", err
		}
	}
	major := module.PathMajorPrefix(suffix)
	if major == "" {
		major = "v0"
	}
	key := major + ".0.0-" + strconv.Itoa(len(v))
	v[key] = version
	return key, nil
}

func (g goModules) readModule(name string, data []byte) bool {
	versions := manifestVersions{}
	f, err := modfile.Parse(name, data, versions.parse)
	if err != nil || f.Module == nil || module.CheckImportPath(f.Module.Mod.Path) != nil {
		return false
	}
	dir := path.Dir(name)
	m := &goModule{path: f.Module.Mod.Path, replaced: localReplacements(dir, f.Replace)}
	g.modules[dir] = m
	g.rows.add(packageRow{path: name, line: f.Module.Syntax.Start.Line, declares: true, ecosystem: ecosystem.Go, name: m.path})
	for _, r := range f.Require {
		row := packageRow{path: name, line: r.Syntax.Start.Line, ecosystem: ecosystem.Go, name: r.Mod.Path, version: versions[r.Mod.Version]}
		for _, to := range m.replaced {
			if to.path == r.Mod.Path {
				row.local = to.dir
			}
		}
		m.requires = append(m.requires, goRequirement{r.Mod.Path, g.rows.add(row)})
	}
	return true
}

func (g goModules) readWorkspace(name string, data []byte) bool {
	f, err := modfile.ParseWork(name, data, manifestVersions{}.parse)
	if err != nil {
		return false
	}
	dir := path.Dir(name)
	w := &goWorkspace{replaced: localReplacements(dir, f.Replace)}
	for _, use := range f.Use {
		if member, ok := within(dir, use.Path); ok {
			w.members = append(w.members, member)
		}
	}
	g.workspaces[dir] = w
	return true
}

func localReplacements(dir string, list []*modfile.Replace) []goReplacement {
	var out []goReplacement
	for _, r := range list {
		target := ""
		if r.New.Version == "" {
			target, _ = within(dir, r.New.Path)
		}
		out = append(out, goReplacement{r.Old.Path, target})
	}
	return out
}

// within joins a slash-separated path written in a manifest to the manifest's
// directory. It reports false for a path that leaves the root.
func within(dir, target string) (string, bool) {
	if path.IsAbs(target) {
		return "", false
	}
	joined := path.Join(dir, target)
	return joined, joined != ".." && !strings.HasPrefix(joined, "../")
}

// nearest returns the closest directory at or above dir that known accepts.
func nearest(dir string, known func(string) bool) (string, bool) {
	for ; ; dir = path.Dir(dir) {
		if known(dir) {
			return dir, true
		}
		if dir == "." {
			return "", false
		}
	}
}

func (g goModules) moduleRoot(dir string) (string, bool) {
	return nearest(dir, func(d string) bool { return g.modules[d] != nil || g.unread[path.Join(d, "go.mod")] != "" })
}

func (g goModules) workspaceRoot(dir string) (string, bool) {
	return nearest(dir, func(d string) bool { return g.workspaces[d] != nil || g.unread[path.Join(d, "go.work")] != "" })
}

func (g goModules) locate(from, importPath string) importTarget {
	main, ok := g.moduleRoot(path.Dir(from))
	if !ok {
		return importTarget{place: placeNoModule}
	}
	var target importTarget
	target.name, target.place = g.directory(main, from, importPath)
	if target.place == placeUnread {
		return target
	}
	longest := g.modules[main].path
	if !goBelow(longest, importPath) {
		longest = ""
	}
	for _, r := range g.modules[main].requires {
		if len(r.path) > len(longest) && goBelow(r.path, importPath) {
			longest, target.requirement = r.path, r.row
		}
	}
	return target
}

// goBelow reports whether importPath is in the module of that path.
func goBelow(module, importPath string) bool {
	return importPath == module || strings.HasPrefix(importPath, module+"/")
}

// directory finds the package that an import path names in a file of the module
// in main.
func (g goModules) directory(main, from, importPath string) (string, importPlace) {
	if g.modules[main] == nil {
		return path.Join(main, "go.mod"), placeUnread
	}
	mains, vendor := []string{main}, main
	var replaced []goReplacement
	if root, ok := g.workspaceRoot(main); ok {
		w := g.workspaces[root]
		if w == nil {
			return path.Join(root, "go.work"), placeUnread
		}
		if slices.Contains(w.members, main) {
			mains, vendor = w.members, root
			replaced = w.replaced
		}
	}
	var best goReplacement
	ours := false
	consider := func(r goReplacement, main bool) {
		if len(r.path) > len(best.path) && goBelow(r.path, importPath) {
			best, ours = r, main
		}
	}
	// The longest module path wins. A main module is never replaced, and a
	// workspace replacement goes before one in a member's go.mod.
	for _, dir := range mains {
		m := g.modules[dir]
		if m == nil {
			return path.Join(dir, "go.mod"), placeUnread
		}
		consider(goReplacement{m.path, dir}, true)
	}
	for _, r := range replaced {
		consider(r, false)
	}
	for _, dir := range mains {
		for _, r := range g.modules[dir].replaced {
			consider(r, false)
		}
	}
	if !goInternal(g.importPathOf(main, path.Dir(from)), importPath) {
		return "", placeElsewhere
	}
	if !ours && g.vendors[vendor] {
		return path.Join(vendor, "vendor", importPath), placeHere
	}
	if best.dir == "" {
		return "", placeElsewhere
	}
	dir := path.Join(best.dir, strings.TrimPrefix(importPath, best.path))
	// A directory below another go.mod belongs to that module.
	if root, _ := g.moduleRoot(dir); root != best.dir {
		return "", placeElsewhere
	}
	return dir, placeHere
}

// importPathOf is the path that the package in dir is imported by, where main is
// the module around it.
func (g goModules) importPathOf(main, dir string) string {
	if _, vendored, ok := strings.Cut("/"+dir, "/vendor/"); ok {
		return vendored
	}
	if main != "." {
		dir = strings.TrimPrefix(strings.TrimPrefix(dir, main), "/")
	}
	return path.Join(g.modules[main].path, dir)
}

// goInternal reports whether from may import a path. Packages below a
// directory named internal are for the tree around that directory.
func goInternal(from, importPath string) bool {
	i := strings.LastIndex("/"+importPath+"/", "/internal/")
	if i < 0 {
		return true
	}
	around := strings.TrimSuffix(importPath[:i], "/")
	return around == "" || from == around || strings.HasPrefix(from, around+"/")
}

// goImportable is the package clause an import of these files names. Files
// that build constraints set apart may carry another clause: package main
// cannot be imported, and the go command skips package documentation.
func goImportable(files []goFile) (string, bool) {
	var names []string
	for _, f := range files {
		if !isGoTest(f.path) && !slices.Contains(names, f.pkg) {
			names = append(names, f.pkg)
		}
	}
	if len(names) > 1 {
		names = slices.DeleteFunc(names, func(name string) bool { return name == "main" || name == "documentation" })
	}
	if len(names) != 1 {
		return "", false
	}
	return names[0], true
}

// goFile is a Go source file as its package sees it. root is the identity of
// its module node.
type goFile struct{ path, pkg, root string }

// goClause is the word that lost text spells when it can hold the package
// clause of a file.
const goClause = "package"

func isGoTest(name string) bool { return strings.HasSuffix(name, "_test.go") }
