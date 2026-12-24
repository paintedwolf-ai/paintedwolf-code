package graph

import (
	"testing"
	"unsafe"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

func TestSummaryStructSizeBounds(t *testing.T) {
	checks := []struct {
		name  string
		got   uintptr
		bound uintptr
	}{
		{"fileSummary", unsafe.Sizeof(fileSummary{}), 768},
		{"string", unsafe.Sizeof(""), 16},
		{"packageExport", unsafe.Sizeof(packageExport{}), 24},
		{"goFuncExport", unsafe.Sizeof(goFuncExport{}), 56},
		{"summaryDecl", unsafe.Sizeof(summaryDecl{}), 216},
		{"reexportEntry", unsafe.Sizeof(reexportEntry{}), 72},
		{"invocation", unsafe.Sizeof(invocation{}), 312},
		{"exportFile", unsafe.Sizeof(exportFile{}), 456},
	}
	for _, c := range checks {
		if c.got > c.bound {
			t.Errorf("%s actual size %d exceeds fileSummary.bytes() charge %d", c.name, c.got, c.bound)
		}
	}
}

func TestSummaryOriginsAndDeferredBinding(t *testing.T) {
	// 1. narrowDecls across QL, Swift, and C++.
	qlOpts := []decl{
		{id: "q1", kind: "function", params: paramShape{count: 1}},
		{id: "q2", kind: "function", params: paramShape{count: 2}},
	}
	if got := narrowDecls("ql", qlOpts, argShape{count: 2}); len(got) != 1 || got[0].id != "q2" {
		t.Fatalf("ql narrowDecls got %+v, want q2", got)
	}
	swiftOpts := []decl{
		{id: "s1", kind: "function", params: paramShape{count: 1, labels: []string{"other"}}},
		{id: "s2", kind: "function", params: paramShape{count: 1, labels: []string{"label"}}},
	}
	if got := narrowDecls("swift", swiftOpts, argShape{count: 1, labels: []string{"label"}}); len(got) != 1 || got[0].id != "s2" {
		t.Fatalf("swift narrowDecls got %+v, want s2", got)
	}
	cppOpts := []decl{
		{id: "c1", kind: "function", params: paramShape{count: 1, literal: []string{"double"}, exact: true}},
		{id: "c2", kind: "function", params: paramShape{count: 1, literal: []string{"int"}, exact: true}},
	}
	if got := narrowDecls("cpp", cppOpts, argShape{count: 1, literal: []string{"int"}, exact: true}); len(got) != 1 || got[0].id != "c2" {
		t.Fatalf("cpp narrowDecls got %+v, want c2", got)
	}
	if got := narrowDecls("cpp", cppOpts, argShape{count: 1, exact: false}); len(got) != 2 {
		t.Fatalf("cpp non-exact narrowDecls should keep both candidates, got %d", len(got))
	}

	// 2. summaryView origins implementation for Go package, declared package, and JS re-export.
	goFile := File{Path: "pkg/a.go", Lang: "go", Digest: "d1"}
	goFn := summaryDecl{point: point{index: 1, node: Node{Line: 2}}, scope: 0, name: "Helper", qualified: "pkg.Helper", kind: "function", exported: true}
	javaFile := File{Path: "pkg/B.java", Lang: "java", Digest: "d2"}
	javaCls := summaryDecl{point: point{index: 1, node: Node{Line: 2}}, scope: 0, name: "B", qualified: "pkg.B", kind: "class", exported: true}
	javaMeth := summaryDecl{point: point{index: 2, node: Node{Line: 3}}, scope: 1, name: "f", qualified: "pkg.B.f", kind: "function", exported: true, static: true}
	jsTarget := File{Path: "real.js", Lang: "javascript", Digest: "d3"}
	jsMod := summaryDecl{point: point{index: 0}, name: "real", kind: "module", exported: true}
	jsFn := summaryDecl{point: point{index: 1, node: Node{Line: 1}}, scope: 0, name: "run", qualified: "real.run", kind: "function", exported: true}
	jsReexp := File{Path: "index.js", Lang: "javascript", Digest: "d4"}
	jsReMod := summaryDecl{point: point{index: 0}, name: "index", kind: "module", exported: true}

	sumJava := &fileSummary{
		context: "ctx-java",
		exports: fileExports{
			file:     javaFile,
			packages: []packageExport{{name: "pkg.B", index: 1}},
			decls:    []summaryDecl{javaCls, javaMeth},
		},
	}
	sumJSReal := &fileSummary{
		context: "ctx-js-real",
		exports: fileExports{
			file:    jsTarget,
			modules: []string{"real"},
			decls:   []summaryDecl{jsMod, jsFn},
		},
	}
	sumJSIdx := &fileSummary{
		context: "ctx-js-idx",
		exports: fileExports{
			file:      jsReexp,
			modules:   []string{"index"},
			decls:     []summaryDecl{jsReMod},
			reexports: []reexportEntry{{scope: 0, alias: "run", module: "./real", name: "run"}},
		},
		sites: fileSites{
			calls: []invocation{{
				deferred: deferredRef{
					kind: deferImport, lang: "javascript", module: "index", name: "run",
					args: argShape{count: 1, labels: []string{"x"}, literal: []string{"int"}, exact: true},
				},
			}},
		},
	}
	if sumJava.bytes() <= 0 || sumJSReal.bytes() <= 0 || sumJSIdx.bytes() <= 0 {
		t.Fatalf("expected positive summary bytes")
	}

	v := &summaryView{
		root:   "test-root",
		layout: layoutOf([]File{goFile, javaFile, jsTarget, jsReexp}),
		byPath: map[string]*exportFile{
			javaFile.Path: {
				file:  javaFile,
				decls: []summaryDecl{javaCls, javaMeth},
			},
			jsTarget.Path: {
				file:     jsTarget,
				hasRoot:  true,
				rootDecl: jsMod,
				decls:    []summaryDecl{jsFn},
			},
			jsReexp.Path: {
				file:      jsReexp,
				hasRoot:   true,
				rootDecl:  jsReMod,
				reexports: []reexportEntry{{scope: 0, alias: "run", module: "./real", name: "run"}},
			},
		},
		modules: map[namespace][]*exportFile{
			moduleKey("javascript", "real"): {{
				file:     jsTarget,
				hasRoot:  true,
				rootDecl: jsMod,
				decls:    []summaryDecl{jsFn},
			}},
			moduleKey("javascript", "index"): {{
				file:      jsReexp,
				hasRoot:   true,
				rootDecl:  jsReMod,
				reexports: []reexportEntry{{scope: 0, alias: "run", module: "./real", name: "run"}},
			}},
		},
		pkgEntries: map[namespace][]pkgDeclEntry{
			{lang: "java", name: "pkg.B"}: {{file: javaFile, decl: javaCls}},
		},
		goFuncs: map[goFunction][]pkgDeclEntry{
			{dir: "pkg", pkg: "pkg", name: "Helper"}: {{file: goFile, decl: goFn}},
		},
	}
	v.leftOut.init(false, nil, nil)
	noted := 0
	note := func(string, string) { noted++ }

	if got, reason := bindDeferred(v, note, caller{}, deferredRef{kind: deferNone}); len(got) != 0 || reason != relation.ReasonUnresolvedTarget {
		t.Fatalf("deferNone got (%+v, %q)", got, reason)
	}
	if got, reason := bindDeferred(v, note, caller{}, deferredRef{kind: deferGoPackage, lang: "go", dir: "pkg", pkg: "pkg", name: "Helper"}); len(got) != 1 || got[0].name != "Helper" || reason != relation.ReasonLexicalBinding {
		t.Fatalf("deferGoPackage got (%+v, %q)", got, reason)
	}
	if got, reason := bindDeferred(v, note, caller{}, deferredRef{kind: deferImport, lang: "java", module: "pkg.B", name: "f"}); len(got) != 1 || got[0].qualified != "pkg.B.f" || reason != relation.ReasonImportBinding {
		t.Fatalf("java deferImport got (%+v, %q)", got, reason)
	}
	if got, reason := bindDeferred(v, note, caller{path: "app.js"}, deferredRef{kind: deferImport, lang: "javascript", module: "./index", name: "run"}); len(got) != 1 || got[0].qualified != "real.run" || reason != relation.ReasonImportBinding {
		t.Fatalf("js reexport deferImport got (%+v, %q)", got, reason)
	}

	// 3. Left-out uncertainty propagates through summaryView origins.
	v.leftOut.byGoDir["pkg"] = []omission{{file: File{Path: "pkg/other.go", Lang: "go"}, reason: "oversized"}}
	if got, reason := bindDeferred(v, note, caller{}, deferredRef{kind: deferGoPackage, lang: "go", dir: "pkg", pkg: "pkg", name: "Helper"}); len(got) != 0 || reason != relation.ReasonOriginLeftOut || noted == 0 {
		t.Fatalf("left-out go dir got (%+v, %q, noted=%d)", got, reason, noted)
	}
}
