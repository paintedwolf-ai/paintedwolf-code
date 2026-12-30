package graph

import (
	"context"
	"errors"
	"path"
	"strings"
	"unicode"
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
	*analysis
	inventory []File
	root      string
	releases  []func()
	ctx       context.Context
	source    *Source
	near      NearView
	modules   map[string]map[string][]File
	read      map[string]bool
	err       error
	// most bounds what is read, and tooMany is set when it did not suffice.
	most      *UseLimit
	tooMany   bool
	readFiles int
	readBytes int64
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
		analysis:  a,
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
		r.leftOut.partial = true
		err = nil
	}
	return files, err
}

func (r *reach) need(files []File) {
	var unread []File
	for _, f := range files {
		if !r.read[f.Path] {
			unread = append(unread, f)
		}
	}
	if r.err != nil || r.tooMany || len(unread) == 0 {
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
	if err == nil && !r.fits(pinned) {
		r.tooMany = true
		return
	}
	for _, f := range unread {
		r.read[f.Path] = true
	}
	for _, f := range pinned {
		r.readFiles++
		r.readBytes += f.Size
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
		return r.leftOut.add(r.ctx, r.source, r.layout, omission{file: f, reason: "missing_grammar"})
	}
	if f.Size > MaxFileBytes {
		return r.leftOut.add(r.ctx, r.source, r.layout, omission{file: f, reason: "oversized"})
	}
	e, err := r.source.cache.get(r.ctx, key{r.source.version, f}, r.source.parser, r.source.view, r.source.transient)
	switch {
	case errors.Is(err, errParse), errors.Is(err, ErrSyntax):
		return r.leftOut.add(r.ctx, r.source, r.layout, omission{file: f, reason: "parse_error"})
	case errors.Is(err, ErrSourceChanged):
		return r.leftOut.add(r.ctx, r.source, r.layout, omission{file: f, reason: "source_changed"})
	case errors.Is(err, ErrLimit):
		return r.leftOut.add(r.ctx, r.source, r.layout, omission{file: f, reason: "resource_limit"})
	case err != nil:
		return err
	}
	if err := r.source.chargeTo(r.ctx, &r.releases, demand{"calls": true}.estimate(e.data)); err != nil {
		r.source.cache.unpin(e)
		if errors.Is(err, ErrLimit) {
			return r.leftOut.add(r.ctx, r.source, r.layout, omission{file: f, reason: "resource_limit"})
		}
		return err
	}
	r.releases = append(r.releases, func() { r.source.cache.unpin(e) })
	before := len(r.docs)
	if err := r.analysis.index(r.ctx, r.root, e.data); err != nil {
		return err
	}
	if len(r.docs) == before {
		return nil
	}
	d := r.docs[len(r.docs)-1]
	if d.unit.malformed {
		if err := r.leftOut.add(r.ctx, r.source, r.layout, omission{file: f, reason: "parse_recovery", loss: d.unit.loss}); err != nil {
			return err
		}
	}
	pkg, pkgs, goFns := extractDocNamespaces(d)
	if d.unit.file.Lang == "go" && pkg != "" {
		d.packageName = pkg
		dir := path.Dir(d.unit.file.Path)
		r.goFiles[dir] = append(r.goFiles[dir], goFile{d.unit.file.Path, pkg, d.ids[0]})
		for _, g := range goFns {
			key := goFunction{dir, pkg, g.name}
			r.goFunctions[key] = append(r.goFunctions[key], d.decls[g.index])
		}
	}
	for _, p := range pkgs {
		k := namespace{d.unit.file.Lang, p.name}
		r.packages[k] = append(r.packages[k], d.decls[p.index])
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

// fits reports whether the limit still covers files.
func (r *reach) fits(files []File) bool {
	if r.most == nil {
		return true
	}
	count, size := r.readFiles, r.readBytes
	for _, f := range files {
		if !r.read[f.Path] {
			count++
			size += f.Size
		}
	}
	return count <= r.most.Files && size <= r.most.Bytes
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
			for _, name := range r.layout.moduleKeys(f) {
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
		if f.Lang == lang && (lang != "swift" || r.layout.swiftTarget(f.Path) == pkg) {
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

func (r *reach) moduleOrigins(lang, module, name string) ([]decl, certainty, string) {
	r.needModule(lang, module)
	return r.analysis.moduleOrigins(lang, module, name)
}

func (r *reach) packageOrigins(lang, pkg, name string) ([]decl, certainty, string) {
	r.needPackage(lang, pkg)
	return r.analysis.packageOrigins(lang, pkg, name)
}

func (r *reach) goPackage(dir string) ([]goFile, certainty, string) {
	r.needGoDir(dir)
	return r.analysis.goPackage(dir)
}

func (r *reach) goPackageFunctions(dir, pkg, name string) ([]decl, certainty, string) {
	r.needGoDir(dir)
	return r.analysis.goPackageFunctions(dir, pkg, name)
}

// A write from another file changes what runs, not what a name refers to, so
// no file is read to look for one.
func (r *reach) pythonModuleKind(module string) (pythonModule, certainty, string) {
	r.needModule("python", module)
	r.writes = nil
	return r.analysis.pythonModuleKind(module)
}
