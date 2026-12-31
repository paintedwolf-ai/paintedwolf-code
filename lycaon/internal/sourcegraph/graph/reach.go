package graph

import (
	"context"
	"errors"
	"path"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
)

// NearView names files before reading them, so that a question about one place
// reads only the files that can decide it.
type NearView interface {
	PathInventory
	// Paths lists every file without its digest and size.
	Paths(context.Context) ([]File, error)
	// Mentioning keeps the files whose text can hold word in any case.
	Mentioning(ctx context.Context, files []File, word string) ([]File, error)
}

// reach answers origin questions as a whole-inventory analysis does, reading
// each file when the first question that it can decide is asked.
type reach struct {
	a         *analysis
	inventory []File
	root      string
	releases  []func()
	ctx       context.Context
	source    *Source
	near      NearView
	modules   map[string]map[string][]File
	read      map[string]bool
	err       error
}

var _ origins = (*reach)(nil)

func (s *Source) newReach(ctx context.Context) (*reach, error) {
	near, _ := s.view.(NearView)
	var listed []File
	partial := false
	if near != nil {
		var err error
		listed, err = near.Paths(ctx)
		if err != nil && !errors.Is(err, ErrInventoryPartial) {
			return nil, err
		}
		partial = err != nil
	} else {
		if err := s.list(ctx); err != nil {
			return nil, err
		}
		listed, partial = s.listed, s.partial
	}
	a := newAnalysis(make(rows), demand{})
	a.goFunctions = map[goFunction][]decl{}
	a.goFiles = map[string][]goFile{}
	a.packages = map[namespace][]decl{}
	r := &reach{
		a:         a,
		inventory: sources(listed),
		root:      fingerprint(s.id.RootID, s.id.Visibility, s.id.SnapshotID, s.version),
		ctx:       ctx,
		source:    s,
		near:      near,
		modules:   map[string]map[string][]File{},
		read:      map[string]bool{},
	}
	layoutFiles := listed
	if near != nil {
		var manifestPaths []string
		for _, f := range listed {
			if m, ok := manifestOf(f.Path); ok && m.read != nil {
				manifestPaths = append(manifestPaths, f.Path)
			}
		}
		if len(manifestPaths) > 0 {
			pinned, err := r.pin(manifestPaths...)
			if err != nil {
				r.release()
				return nil, err
			}
			byPath := make(map[string]File, len(pinned))
			for _, f := range pinned {
				byPath[f.Path] = f
			}
			layoutFiles = make([]File, 0, len(listed))
			for _, f := range listed {
				if p, ok := byPath[f.Path]; ok {
					layoutFiles = append(layoutFiles, p)
				} else if m, ok := manifestOf(f.Path); !ok || m.read == nil {
					layoutFiles = append(layoutFiles, f)
				}
			}
		}
	}
	layout, err := s.layoutFrom(ctx, layoutFiles, true, &r.releases)
	if err != nil {
		r.release()
		return nil, err
	}
	a.layout = layout
	a.leftOut.init(partial, s.visible(), layout.unread)
	a.origins = r
	return r, nil
}

func (r *reach) release() { rollbackSlice(&r.releases, 0) }

// pin returns the readable files among paths with the digests a read needs.
func (r *reach) pin(paths ...string) ([]File, error) {
	if r.near == nil {
		return SelectFiles(r.inventory, paths), nil
	}
	files, err := r.near.FilesAt(r.ctx, ReadsPath, paths...)
	if errors.Is(err, ErrInventoryPartial) {
		r.a.leftOut.partial = true
		err = nil
	}
	return files, err
}

func (r *reach) need(files []File) {
	var unread []File
	for _, f := range files {
		if !r.read[f.Path] {
			r.read[f.Path] = true
			unread = append(unread, f)
		}
	}
	if r.err != nil || len(unread) == 0 {
		return
	}
	pinned, err := unread, error(nil)
	if r.near != nil {
		paths := make([]string, len(unread))
		for i, f := range unread {
			paths[i] = f.Path
		}
		pinned, err = r.pin(paths...)
	}
	if err != nil {
		r.err = err
		return
	}
	for _, f := range pinned {
		if err := r.indexFile(f); err != nil {
			r.err = err
			return
		}
	}
}

func (r *reach) indexFile(f File) error {
	if _, ok := providers[f.Lang]; !ok {
		return r.a.leftOut.add(r.ctx, r.source, r.a.layout, omission{file: f, reason: "missing_grammar"})
	}
	if f.Size > MaxFileBytes {
		return r.a.leftOut.add(r.ctx, r.source, r.a.layout, omission{file: f, reason: "oversized"})
	}
	e, err := r.source.cache.get(r.ctx, key{r.source.version, f}, r.source.parser, r.source.view, r.source.transient)
	switch {
	case errors.Is(err, errParse), errors.Is(err, ErrSyntax):
		return r.a.leftOut.add(r.ctx, r.source, r.a.layout, omission{file: f, reason: "parse_error"})
	case errors.Is(err, ErrSourceChanged):
		return r.a.leftOut.add(r.ctx, r.source, r.a.layout, omission{file: f, reason: "source_changed"})
	case errors.Is(err, ErrLimit):
		return r.a.leftOut.add(r.ctx, r.source, r.a.layout, omission{file: f, reason: "resource_limit"})
	case err != nil:
		return err
	}
	if err := r.source.chargeTo(r.ctx, &r.releases, demand{"calls": true}.estimate(e.data)); err != nil {
		r.source.cache.unpin(e)
		if errors.Is(err, ErrLimit) {
			return r.a.leftOut.add(r.ctx, r.source, r.a.layout, omission{file: f, reason: "resource_limit"})
		}
		return err
	}
	r.releases = append(r.releases, func() { r.source.cache.unpin(e) })
	before := len(r.a.docs)
	if err := r.a.index(r.ctx, r.root, e.data); err != nil {
		return err
	}
	if len(r.a.docs) == before {
		return nil
	}
	d := r.a.docs[len(r.a.docs)-1]
	if d.unit.malformed {
		if err := r.a.leftOut.add(r.ctx, r.source, r.a.layout, omission{file: f, reason: "parse_recovery", loss: d.unit.loss}); err != nil {
			return err
		}
	}
	pkg := d.packageName
	pkgs, goFns := extractDocNamespaces(d)
	if d.unit.file.Lang == "go" && pkg != "" {
		dir := path.Dir(d.unit.file.Path)
		r.a.goFiles[dir] = append(r.a.goFiles[dir], goFile{d.unit.file.Path, pkg, d.ids[0]})
		for _, g := range goFns {
			key := goFunction{dir, pkg, g.name}
			r.a.goFunctions[key] = append(r.a.goFunctions[key], d.decls[g.index])
		}
	}
	for _, p := range pkgs {
		k := namespace{d.unit.file.Lang, p.name}
		r.a.packages[k] = append(r.a.packages[k], d.decls[p.index])
	}
	for i := range d.unit.nodes {
		if d.unit.fault(i) {
			continue
		}
		formImport(d, i)
		loadImport(d, i)
	}
	d.finalizeExports()
	return nil
}

func (r *reach) needModule(lang, module string) {
	family := moduleKey(lang, "").lang
	names := r.modules[family]
	if names == nil {
		names = map[string][]File{}
		for _, f := range r.inventory {
			if moduleKey(f.Lang, "").lang != family {
				continue
			}
			for _, name := range r.a.layout.moduleKeys(f) {
				names[name] = append(names[name], f)
			}
		}
		r.modules[family] = names
	}
	r.need(names[module])
}

// needPackage reads every file that can declare pkg. A declaration spells at
// least the last word of the name it gives.
func (r *reach) needPackage(lang, pkg string) {
	if file, ok := strings.CutPrefix(pkg, macroUseKeyword); ok {
		r.need(SelectFiles(r.inventory, []string{file}))
		return
	}
	var files []File
	for _, f := range r.inventory {
		if f.Lang == lang && (lang != "swift" || r.a.layout.swiftTarget(f.Path) == pkg) {
			files = append(files, f)
		}
	}
	if lang != "swift" && r.near != nil && r.err == nil {
		files, r.err = r.near.Mentioning(r.ctx, files, lastWord(pkg))
	}
	r.need(files)
}

func (r *reach) needGoDir(dir string) {
	var files []File
	for _, f := range r.inventory {
		if f.Lang == "go" && path.Dir(f.Path) == dir {
			files = append(files, f)
		}
	}
	r.need(files)
}

func lastWord(name string) string {
	word := func(c rune) bool { return c == '_' || unicode.IsLetter(c) || unicode.IsDigit(c) }
	name = strings.TrimRightFunc(name, func(c rune) bool { return !word(c) })
	return name[strings.LastIndexFunc(name, func(c rune) bool { return !word(c) })+1:]
}

func (r *reach) crateOf(file File) cratePlace { return r.a.crateOf(file) }

func (r *reach) locate(lang, from, written string) importTarget {
	return r.a.locate(lang, from, written)
}

func (r *reach) originDecls(origin decl, name string) []decl {
	return r.a.originDecls(origin, name)
}

func (r *reach) originReexport(origin decl, name string) (reexport, bool) {
	return r.a.originReexport(origin, name)
}

func (r *reach) originStars(origin decl) []filefacts.Star {
	return r.a.originStars(origin)
}

func (r *reach) moduleOrigins(lang, module, name string) ([]decl, certainty, string) {
	r.needModule(lang, module)
	return r.a.moduleOrigins(lang, module, name)
}

func (r *reach) packageOrigins(lang, pkg, name string) ([]decl, certainty, string) {
	r.needPackage(lang, pkg)
	return r.a.packageOrigins(lang, pkg, name)
}

func (r *reach) goPackage(dir string) ([]goFile, certainty, string) {
	r.needGoDir(dir)
	return r.a.goPackage(dir)
}

func (r *reach) goPackageFunctions(dir, pkg, name string, includeTests bool) ([]decl, certainty, string) {
	r.needGoDir(dir)
	return r.a.goPackageFunctions(dir, pkg, name, includeTests)
}

// A write from another file changes what runs, not what a name refers to, so
// no file is read to look for one.
func (r *reach) pythonModuleKind(module string) (pythonModule, certainty, string) {
	r.needModule("python", module)
	r.a.writes = nil
	return r.a.pythonModuleKind(module)
}
