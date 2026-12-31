package graph

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
)

// MaxManifestBytes bounds one manifest.
const MaxManifestBytes = 64 << 10

// manifestReader takes what a manifest says about module names into the
// layout. It reports false for a file its ecosystem would not accept.
type manifestReader struct {
	// langs are the languages whose modules it decides, the first of which its
	// gaps are reported for.
	langs string
	// binding marks a manifest that only imports are looked up by. The others
	// also decide the qualified names of definitions.
	binding bool
	// work is what reading it takes at once, per byte of the file.
	work int64
	// read is nil when the presence of the file is all it says.
	read func(l sourceLayout, name string, data []byte) bool
}

// manifests names the files that decide how a language's modules are named, by
// base name or, below a directory of a fixed name, by both.
var manifests = map[string]manifestReader{
	"go.mod": {"go", true, 48, func(l sourceLayout, name string, data []byte) bool {
		return l.golang.readModule(name, data)
	}},
	"go.work": {"go", true, 48, func(l sourceLayout, name string, data []byte) bool {
		return l.golang.readWorkspace(name, data)
	}},
	goVendored: {"go", true, 0, nil},
	"package.json": {webLanguages, true, 8, func(l sourceLayout, name string, data []byte) bool {
		return l.web.readPackage(name, data)
	}},
	"pnpm-workspace.yaml": {webLanguages, true, 48, func(l sourceLayout, name string, data []byte) bool {
		return l.web.readWorkspace(name, data)
	}},
	"Cargo.toml": {"rust", true, 48, func(l sourceLayout, name string, data []byte) bool {
		return l.crates.read("rust", name, data)
	}},
	"Scarb.toml": {"cairo", true, 48, func(l sourceLayout, name string, data []byte) bool {
		return l.crates.read("cairo", name, data)
	}},
	"pubspec.yaml": {"dart", true, 48, func(l sourceLayout, name string, data []byte) bool {
		return l.dart.read(name, data)
	}},
	"tsconfig.json": {webLanguages, true, 8, readWebConfig},
	"jsconfig.json": {webLanguages, true, 8, readWebConfig},
}

func readWebConfig(l sourceLayout, name string, data []byte) bool {
	return l.web.readConfig(name, data)
}

func manifestOf(name string) (manifestReader, bool) {
	base := path.Base(name)
	if m, ok := manifests[base]; ok {
		return m, true
	}
	// The parts of a split TypeScript configuration are named tsconfig.*.json.
	if strings.HasPrefix(base, "tsconfig.") && path.Ext(base) == ".json" {
		return manifests["tsconfig.json"], true
	}
	m, ok := manifests[path.Join(path.Base(path.Dir(name)), base)]
	return m, ok
}

// IsManifest reports whether the layout uses the named file.
func IsManifest(name string) bool {
	_, ok := manifestOf(name)
	return ok
}

func manifestsOf(lang string, bindings bool) []string {
	var out []string
	for name, m := range manifests {
		if has(m.langs, lang) && (bindings || !m.binding) {
			out = append(out, name)
		}
	}
	return out
}

// layoutFrom reads the manifests among files into the layout of files, with
// bindings also those that only imports need. What it keeps is charged to dst.
func (s *Source) layoutFrom(ctx context.Context, files []File, bindings bool, dst *[]func()) (sourceLayout, error) {
	l := layoutOf(files)
	if err := s.pythonLayout(ctx, &l, files); err != nil {
		return sourceLayout{}, err
	}
	for _, f := range files {
		m, ok := manifestOf(f.Path)
		if !ok || m.read == nil || m.binding && !bindings {
			continue
		}
		reason, err := s.readManifest(ctx, l, m, f, dst)
		if err != nil {
			return sourceLayout{}, err
		}
		if reason != "" {
			l.unread[f.Path] = reason
		}
	}
	l.web.settle()
	l.crates.settle()
	return l, nil
}

func (s *Source) readManifest(ctx context.Context, l sourceLayout, m manifestReader, f File, dst *[]func()) (string, error) {
	if f.Size > MaxManifestBytes {
		return "oversized", nil
	}
	mark := len(*dst)
	err := s.chargeTo(ctx, dst, 4<<10+f.Size*m.work)
	var data []byte
	if err == nil {
		data, err = s.view.Read(ctx, f)
	}
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, ErrLimit):
		rollbackSlice(dst, mark)
		return "resource_limit", nil
	case errors.Is(err, ErrSourceChanged):
		rollbackSlice(dst, mark)
		return "source_changed", nil
	case err != nil:
		return "", err
	}
	if !m.read(l, f.Path, data) {
		rollbackSlice(dst, mark)
		return "parse_error", nil
	}
	return "", nil
}

// unreadManifests records the manifests this analysis had to do without. Rows
// that name a module of theirs are incomplete.
func (a *analysis) unreadManifests() {
	for _, name := range slices.Sorted(maps.Keys(a.layout.unread)) {
		m, _ := manifestOf(name)
		lang, _, _ := strings.Cut(m.langs, " ")
		for _, rel := range []string{"refs", "imports", "calls", "unresolved_calls", "call_candidates", "edges", "packages", "exports"} {
			a.gap(File{Path: name, Lang: lang}, rel, a.layout.unread[name], "parse", nil, nil, nil)
		}
	}
}
