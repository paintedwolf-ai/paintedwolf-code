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

// reach answers origin questions as a whole-inventory index does, reading each
// file when the first question that it can decide is asked.
type reach struct {
	*summaryView
	ctx     context.Context
	source  *Source
	near    NearView
	modules map[string]map[string][]File
	read    map[string]bool
	err     error
	// most bounds what is read, and tooMany is set when it did not suffice.
	most      *UseLimit
	tooMany   bool
	readFiles int
	readBytes int64
}

var _ origins = (*reach)(nil)

func (s *Source) newReach(ctx context.Context) (*reach, error) {
	near, _ := s.view.(NearView)
	var files []File
	partial := false
	if near != nil {
		listed, err := near.Paths(ctx)
		if err != nil && !errors.Is(err, ErrInventoryPartial) {
			return nil, err
		}
		files, partial = listed, err != nil
	} else {
		if err := s.list(ctx); err != nil {
			return nil, err
		}
		files, partial = s.inventory, s.partial
	}
	return &reach{summaryView: s.newSummaryView(ctx, files, partial), ctx: ctx, source: s, near: near,
		modules: map[string]map[string][]File{}, read: map[string]bool{}}, nil
}

func (r *reach) release() { rollbackSlice(&r.releases, 0) }

// pin returns the readable files among paths with the digests a read needs.
func (r *reach) pin(paths ...string) ([]File, error) {
	if r.near == nil {
		return SelectFiles(r.inventory, paths), nil
	}
	files, err := r.near.FilesAt(r.ctx, paths...)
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
	if err == nil {
		err = r.charge(r.ctx, &r.releases, summaryFileChargeBytes*int64(len(pinned)))
	}
	if err == nil {
		stream := pass1Stream{s: r.source, v: r.summaryView, files: pinned, workers: MaxWorkers}
		err = stream.run(r.ctx)
	}
	r.err = err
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
			for _, name := range r.layout.moduleNames(f) {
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
		if f.Lang == lang && (lang != "swift" || path.Base(path.Dir(f.Path)) == pkg) {
			files = append(files, f)
		}
	}
	if lang != "swift" && r.near != nil && r.err == nil {
		files, r.err = r.near.Mentioning(r.ctx, files, lastWord(pkg))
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
	return r.summaryView.moduleOrigins(lang, module, name)
}

func (r *reach) packageOrigins(lang, pkg, name string) ([]decl, certainty, string) {
	r.needPackage(lang, pkg)
	return r.summaryView.packageOrigins(lang, pkg, name)
}

func (r *reach) goPackageFunctions(dir, pkg, name string) ([]decl, certainty, string) {
	var files []File
	for _, f := range r.inventory {
		if f.Lang == "go" && path.Dir(f.Path) == dir {
			files = append(files, f)
		}
	}
	r.need(files)
	return r.summaryView.goPackageFunctions(dir, pkg, name)
}

// A write from another file changes what runs, not what a name refers to, so
// no file is read to look for one.
func (r *reach) pythonModuleKind(module string) (pythonModule, certainty, string) {
	r.needModule("python", module)
	r.writes = nil
	return r.summaryView.pythonModuleKind(module)
}
