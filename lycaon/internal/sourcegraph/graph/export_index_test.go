package graph

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"testing"
)

type nthFailBudget struct {
	failAt int
	calls  int
	held   int64
}

func (b *nthFailBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.calls++
	if b.failAt > 0 && b.calls == b.failAt {
		return nil, ErrLimit
	}
	b.held += n
	released := false
	return func() {
		if !released {
			released = true
			b.held -= n
		}
	}, nil
}

// A19: Injecting ErrLimit at every single charge point during copyFileExports
// leaves the export index, aliases, written modules, definition rows,
// uncertainty marks, and invocation account identical to before the copy.
func TestCopyFileExportsAtomicRollbackAtEveryChargePoint(t *testing.T) {
	baseFile := File{Path: "base.py", Lang: "python", Digest: "d0", Size: 10}
	baseSummary := &fileSummary{
		exports: fileExports{
			file:     baseFile,
			module:   "base",
			modules:  []string{"base"},
			modified: []string{"shared_mod"},
			decls: []summaryDecl{
				{point: point{index: 0}, name: "base", qualified: "base", kind: "module", exported: true},
				{point: point{index: 1, node: Node{Line: 1}}, scope: 0, name: "keep", qualified: "base.keep", kind: "function", exported: true},
			},
		},
		sites: fileSites{nodes: 10, sites: 1},
	}

	// Candidate file contributes across every export category: multiple module
	// aliases, a new written module + an already-present written module,
	// exported decls, a package entry, a Go function, a re-export, and defs.
	candFile := File{Path: "pkg/cand.js", Lang: "javascript", Digest: "d1", Size: 20}
	candSummary := &fileSummary{
		exports: fileExports{
			file:        candFile,
			module:      "pkg.cand",
			modules:     []string{"pkg.cand", "cand"},
			modified:    []string{"shared_mod", "cand_only_mod"},
			hasText:     true,
			directProof: true,
			decls: []summaryDecl{
				{point: point{index: 0}, name: "pkg.cand", qualified: "pkg.cand", kind: "module", exported: true},
				{point: point{index: 1, node: Node{Line: 2}}, scope: 0, name: "f1", qualified: "pkg.cand.f1", kind: "function", exported: true},
				{point: point{index: 2, node: Node{Line: 4}}, scope: 0, name: "f2", qualified: "pkg.cand.f2", kind: "function", exported: true},
				{point: point{index: 3, node: Node{Line: 6}}, scope: 0, name: "priv", qualified: "pkg.cand.priv", kind: "function", exported: false},
			},
			packages:    []packageExport{{name: "pkg.C", index: 1}},
			goFunctions: []goFuncExport{{dir: "pkg", pkg: "pkg", name: "f1", slot: 1}},
			reexports:   []reexportEntry{{scope: 0, alias: "re", module: "other", name: "orig"}},
		},
		sites: fileSites{nodes: 25, sites: 3},
	}

	// Also test a recovered file that adds a parse_recovery uncertainty mark
	// before charging definition rows.
	recFile := File{Path: "broken.py", Lang: "python", Digest: "d2", Size: 15}
	recSummary := &fileSummary{
		exports: fileExports{
			file:      recFile,
			module:    "broken",
			modules:   []string{"broken"},
			recovered: true,
			decls: []summaryDecl{
				{point: point{index: 0}, name: "broken", qualified: "broken", kind: "module", exported: true},
			},
		},
		sites: fileSites{nodes: 5},
	}

	for _, tc := range []struct {
		name string
		cand *fileSummary
	}{
		{"full_exports_and_defs", candSummary},
		{"recovered_uncertainty_and_defs", recSummary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// First determine total charge points for copying tc.cand.
			probeBudget := &nthFailBudget{}
			v, defs, releases := makeAtomicTestView(t, probeBudget, baseSummary)
			beforeCalls := probeBudget.calls
			if err := v.copyFileExports(t.Context(), nil, tc.cand, releases, defs); err != nil {
				t.Fatalf("unbounded copyFileExports: %v", err)
			}
			totalChargePoints := probeBudget.calls - beforeCalls
			if totalChargePoints < 2 {
				t.Fatalf("expected multiple charge points, got %d", totalChargePoints)
			}

			for failAt := 1; failAt <= totalChargePoints; failAt++ {
				b := &nthFailBudget{}
				v, defs, releases := makeAtomicTestView(t, b, baseSummary)

				snapHeld := b.held
				snapVisited := v.visited
				snapFiles := len(v.files)
				snapByPath := maps.Clone(v.byPath)
				snapModules := cloneModuleMap(v.modules)
				snapPkgs := clonePkgMap(v.pkgEntries)
				snapGo := cloneGoMap(v.goFuncs)
				snapWrites := maps.Clone(v.writes)
				snapLeftOutLang := cloneOmissionMap(v.leftOut.byLang)
				snapDefsLen := len(defs.byFile)
				snapDefsPaths := maps.Clone(defs.byPath)

				b.failAt = b.calls + failAt
				err := v.copyFileExports(t.Context(), nil, tc.cand, releases, defs)
				if !errors.Is(err, ErrLimit) {
					t.Fatalf("failAt=%d/%d: got err=%v, want ErrLimit", failAt, totalChargePoints, err)
				}
				if b.held != snapHeld {
					t.Fatalf("failAt=%d: held=%d want=%d (leaked charge)", failAt, b.held, snapHeld)
				}
				if v.visited != snapVisited || len(v.files) != snapFiles {
					t.Fatalf("failAt=%d: visited/files mutated: visited=%d/%d files=%d/%d", failAt, v.visited, snapVisited, len(v.files), snapFiles)
				}
				if !reflect.DeepEqual(v.byPath, snapByPath) {
					t.Fatalf("failAt=%d: byPath mutated", failAt)
				}
				if !reflect.DeepEqual(v.modules, snapModules) {
					t.Fatalf("failAt=%d: modules mutated: got=%v want=%v", failAt, v.modules, snapModules)
				}
				if !reflect.DeepEqual(v.pkgEntries, snapPkgs) {
					t.Fatalf("failAt=%d: pkgEntries mutated", failAt)
				}
				if !reflect.DeepEqual(v.goFuncs, snapGo) {
					t.Fatalf("failAt=%d: goFuncs mutated", failAt)
				}
				if !reflect.DeepEqual(v.writes, snapWrites) {
					t.Fatalf("failAt=%d: writes mutated: got=%v want=%v", failAt, v.writes, snapWrites)
				}
				if !reflect.DeepEqual(v.leftOut.byLang, snapLeftOutLang) {
					t.Fatalf("failAt=%d: leftOut mutated: got=%v want=%v", failAt, v.leftOut.byLang, snapLeftOutLang)
				}
				if len(defs.byFile) != snapDefsLen || !reflect.DeepEqual(defs.byPath, snapDefsPaths) {
					t.Fatalf("failAt=%d: defs mutated: len=%d/%d paths=%v/%v", failAt, len(defs.byFile), snapDefsLen, defs.byPath, snapDefsPaths)
				}
			}
		})
	}
}

func makeAtomicTestView(t *testing.T, b *nthFailBudget, base *fileSummary) (*summaryView, *pass1DefCollector, *[]func()) {
	t.Helper()
	var releases []func()
	v := &summaryView{
		root: "atomic-test",
		charge: func(ctx context.Context, dst *[]func(), n int64) error {
			free, err := b.Reserve(ctx, "atomic-test", n)
			if err != nil {
				return err
			}
			*dst = append(*dst, free)
			return nil
		},
		byPath:     map[string]*exportFile{},
		modules:    map[namespace][]*exportFile{},
		pkgEntries: map[namespace][]pkgDeclEntry{},
		goFuncs:    map[goFunction][]pkgDeclEntry{},
		goFiles:    map[string][]goFile{},
	}
	v.leftOut.init(false, nil, nil)
	defs := newPass1DefCollector()
	defs.chargeDst = &releases
	if err := v.copyFileExports(t.Context(), nil, base, &releases, defs); err != nil {
		t.Fatalf("copy base: %v", err)
	}
	return v, defs, &releases
}

func cloneModuleMap(m map[namespace][]*exportFile) map[namespace][]*exportFile {
	out := make(map[namespace][]*exportFile, len(m))
	for k, v := range m {
		out[k] = append([]*exportFile(nil), v...)
	}
	return out
}

func clonePkgMap(m map[namespace][]pkgDeclEntry) map[namespace][]pkgDeclEntry {
	out := make(map[namespace][]pkgDeclEntry, len(m))
	for k, v := range m {
		out[k] = append([]pkgDeclEntry(nil), v...)
	}
	return out
}

func cloneGoMap(m map[goFunction][]pkgDeclEntry) map[goFunction][]pkgDeclEntry {
	out := make(map[goFunction][]pkgDeclEntry, len(m))
	for k, v := range m {
		out[k] = append([]pkgDeclEntry(nil), v...)
	}
	return out
}

func cloneOmissionMap(m map[string][]omission) map[string][]omission {
	out := make(map[string][]omission, len(m))
	for k, v := range m {
		out[k] = append([]omission(nil), v...)
	}
	return out
}
