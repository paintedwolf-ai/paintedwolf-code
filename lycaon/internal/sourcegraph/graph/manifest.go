package graph

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"
)

// MaxManifestBytes bounds one manifest.
const MaxManifestBytes = 64 << 10

// manifestReader takes what a manifest says about module names into the
// layout. It reports false for a file its ecosystem would not accept.
type manifestReader struct {
	lang string
	// binding marks a manifest that only imports are looked up by. The others
	// also decide the qualified names of definitions.
	binding bool
	// read is nil when the presence of the file is all it says.
	read func(l sourceLayout, name, digest string, data []byte) bool
}

// manifests names the files that decide how a language's modules are named, by
// base name or, below a directory of a fixed name, by both. This is the one list of them: a view lists them beside the source
// files, and the layout reads them.
var manifests = map[string]manifestReader{
	"go.mod": {"go", true, func(l sourceLayout, name, digest string, data []byte) bool {
		return l.golang.readModule(name, digest, data)
	}},
	"go.work": {"go", true, func(l sourceLayout, name, _ string, data []byte) bool {
		return l.golang.readWorkspace(name, data)
	}},
	goVendored: {"go", true, nil},
}

func manifestOf(name string) (manifestReader, bool) {
	base := path.Base(name)
	if m, ok := manifests[base]; ok {
		return m, true
	}
	m, ok := manifests[path.Join(path.Base(path.Dir(name)), base)]
	return m, ok
}

// IsManifest reports whether a view lists name although no grammar reads it.
func IsManifest(name string) bool {
	_, ok := manifestOf(name)
	return ok
}

func manifestsOf(lang string, bindings bool) []string {
	var out []string
	for name, m := range manifests {
		if m.lang == lang && (bindings || !m.binding) {
			out = append(out, name)
		}
	}
	return out
}

// layoutFrom reads the manifests among files into the layout of files, with
// bindings also those that only imports need. What it keeps is charged to dst.
func (s *Source) layoutFrom(ctx context.Context, files []File, bindings bool, dst *[]func()) (sourceLayout, error) {
	l := layoutOf(files)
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
	return l, nil
}

func (s *Source) readManifest(ctx context.Context, l sourceLayout, m manifestReader, f File, dst *[]func()) (string, error) {
	if f.Size > MaxManifestBytes {
		return "oversized", nil
	}
	mark := len(*dst)
	err := s.chargeTo(ctx, dst, 4<<10+f.Size*48)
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
	if !m.read(l, f.Path, f.Digest, data) {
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
		for _, rel := range []string{"refs", "imports", "calls", "unresolved_calls", "call_candidates", "edges"} {
			a.gap(File{Path: name, Lang: m.lang}, rel, a.layout.unread[name], "parse", nil, nil, nil)
		}
	}
}
