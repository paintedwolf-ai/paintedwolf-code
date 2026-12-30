package graph

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path"
	"reflect"
	"slices"
	"testing"
)

type langFixture struct {
	id           Identity
	files        map[string]File
	bodies       map[string]string
	partialAt    map[string]bool
	partialFull  bool
	opened       []string
	markerProbes []string
	allowFiles   bool
}

func newLangFixture(entries map[string]struct{ lang, src string }) *langFixture {
	f := &langFixture{
		id:        Identity{RootID: "root", SnapshotID: "snap-1", Label: "Draft", Visibility: "session"},
		files:     make(map[string]File, len(entries)),
		bodies:    make(map[string]string, len(entries)),
		partialAt: map[string]bool{},
	}
	for p, entry := range entries {
		f.files[p] = File{
			Path:   p,
			Lang:   entry.lang,
			Size:   int64(len(entry.src)),
			Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(entry.src))),
		}
		f.bodies[p] = entry.src
	}
	return f
}

func (f *langFixture) Identity() Identity { return f.id }

func (f *langFixture) Files(context.Context, Reads) ([]File, error) {
	if !f.allowFiles {
		return nil, fmt.Errorf("unexpected full Files call")
	}
	out := make([]File, 0, len(f.files))
	for _, file := range f.files {
		out = append(out, file)
	}
	if f.partialFull {
		return out, ErrInventoryPartial
	}
	return out, nil
}

func (f *langFixture) PythonPackageMarker(_ context.Context, dir string) (PackageMarker, error) {
	f.markerProbes = append(f.markerProbes, dir)
	marker := dir + "/__init__.py"
	if f.partialAt[marker] {
		return PackageMarkerUnknown, nil
	}
	if file, ok := f.files[marker]; ok && file.Lang == "python" {
		return PackageMarkerPresent, nil
	}
	return PackageMarkerAbsent, nil
}

func (f *langFixture) FilesAt(_ context.Context, target string) ([]File, error) {
	f.opened = append(f.opened, target)
	if f.partialAt[target] {
		return nil, ErrInventoryPartial
	}
	if file, ok := f.files[target]; ok {
		return []File{file}, nil
	}
	return nil, nil
}

func (f *langFixture) Read(_ context.Context, file File) ([]byte, error) {
	return []byte(f.bodies[file.Path]), nil
}

func (f *langFixture) Validate(context.Context) error { return nil }

// declParser emits a root node and a single named function definition `f`
// so every language produces both module and function definitions.
type declParser struct{}

func (declParser) Version() string { return "decl-test-v1" }

func (declParser) Parse(_ context.Context, _ File, b []byte) (Syntax, error) {
	end := max(len(b), 1)
	return Syntax{
		Nodes: []Node{
			{Kind: "module", Line: 1, Column: 1, Start: 0, End: end, Parent: -1},
			{Kind: "function_definition", Line: 1, Column: 1, Start: 0, End: end, Parent: 0},
		},
		Declarations: []Declaration{
			{Kind: "function", Name: "f", Start: 0, End: end},
		},
	}, nil
}

func definitionsForPath(rows [][]any, target string) [][]any {
	var out [][]any
	for _, row := range rows {
		if len(row) > 4 && row[4] == target {
			out = append(out, row)
		}
	}
	return out
}

type definitionFileSpec struct{ lang, src string }

type definitionMatchCase struct {
	name             string
	target           string
	folderPrefix     string
	wantQual         string
	wantMarkerProbes []string
	files            map[string]definitionFileSpec
}

func TestDefinitionsMatchAcrossExactPathFolderAndWholeProject(t *testing.T) {
	type fileSpec = definitionFileSpec
	cases := []definitionMatchCase{
		{
			name:             "python_src_package_marker",
			target:           "src/pkg/core.py",
			folderPrefix:     "src/pkg/",
			wantQual:         "pkg.core.f",
			wantMarkerProbes: []string{"src", "src/pkg"},
			files: map[string]fileSpec{
				"src/pkg/__init__.py": {"python", ""},
				"src/pkg/core.py":     {"python", "def f(): pass\n"},
			},
		},
		{
			name:             "python_namespace_portion_under_package",
			target:           "src/pkg/sub/core.py",
			folderPrefix:     "src/pkg/sub/",
			wantQual:         "pkg.sub.core.f",
			wantMarkerProbes: []string{"src", "src/pkg", "src/pkg/sub"},
			files: map[string]fileSpec{
				"src/pkg/__init__.py": {"python", ""},
				"src/pkg/sub/core.py": {"python", "def f(): pass\n"},
			},
		},
		{
			name:             "python_init_file_itself",
			target:           "src/pkg/__init__.py",
			folderPrefix:     "src/pkg/",
			wantQual:         "pkg.f",
			wantMarkerProbes: []string{"src", "src/pkg"},
			files: map[string]fileSpec{
				"src/pkg/__init__.py": {"python", "def f(): pass\n"},
			},
		},
		{
			name:             "python_without_package_markers",
			target:           "src/pkg/core.py",
			folderPrefix:     "src/pkg/",
			wantQual:         "src.pkg.core.f",
			wantMarkerProbes: []string{"src", "src/pkg"},
			files: map[string]fileSpec{
				"src/pkg/core.py": {"python", "def f(): pass\n"},
			},
		},
		{
			name:         "go_with_gomod",
			target:       "internal/pkg/core.go",
			folderPrefix: "internal/pkg/",
			wantQual:     "internal.pkg.f",
			files: map[string]fileSpec{
				"go.mod":               {"text", "module example.com/app\n"},
				"internal/pkg/core.go": {"go", "package pkg\nfunc f() {}\n"},
			},
		},
		{
			name:         "typescript_with_package_json",
			target:       "packages/web/src/core.ts",
			folderPrefix: "packages/web/src/",
			wantQual:     "packages.web.src.core.f",
			files: map[string]fileSpec{
				"package.json":             {"json", `{"name":"root"}`},
				"packages/web/src/core.ts": {"typescript", "export function f() {}\n"},
			},
		},
		{
			name:         "javascript_with_package_json",
			target:       "src/lib/core.js",
			folderPrefix: "src/lib/",
			wantQual:     "src.lib.core.f",
			files: map[string]fileSpec{
				"package.json":    {"json", `{"name":"root"}`},
				"src/lib/core.js": {"javascript", "export function f() {}\n"},
			},
		},
		{
			name:         "rust_with_cargo_and_mod",
			target:       "crates/core/src/lib.rs",
			folderPrefix: "crates/core/src/",
			wantQual:     "crates.core.src.lib.f",
			files: map[string]fileSpec{
				"crates/core/Cargo.toml": {"toml", "[package]\nname = \"core\"\n"},
				"crates/core/src/lib.rs": {"rust", "pub fn f() {}\n"},
			},
		},
		{
			name:         "java_nested_package",
			target:       "src/main/java/app/Core.java",
			folderPrefix: "src/main/java/app/",
			wantQual:     "src.main.java.app.Core.f",
			files: map[string]fileSpec{
				"pom.xml":                     {"xml", "<project/>"},
				"src/main/java/app/Core.java": {"java", "class Core { void f() {} }\n"},
			},
		},
		{
			name:         "ruby_nested_file",
			target:       "lib/app/core.rb",
			folderPrefix: "lib/app/",
			wantQual:     "lib.app.core.f",
			files: map[string]fileSpec{
				"lib/app/core.rb": {"ruby", "def f; end\n"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertDefinitionsMatchAcrossScopes(t, tc)
		})
	}
}

func assertDefinitionsMatchAcrossScopes(t *testing.T, tc definitionMatchCase) {
	t.Helper()
	entries := make(map[string]struct{ lang, src string }, len(tc.files))
	for p, spec := range tc.files {
		entries[p] = struct{ lang, src string }{spec.lang, spec.src}
	}

	// 1. Cold exact path (full inventory not loaded; Files() forbidden).
	coldView := newLangFixture(entries)
	coldCache := NewCacheWithBudget(nil)
	defer coldCache.Close()
	coldSrc := NewSourceWithBudget(coldCache, coldView, declParser{}, coldCache.memory.external)
	defer coldSrc.Close()

	coldPathSnap, err := coldSrc.LoadPath(t.Context(), []string{"definitions"}, tc.target)
	if err != nil {
		t.Fatalf("cold LoadPath(%q): %v", tc.target, err)
	}
	coldPathDefs := definitionsForPath(coldPathSnap.Tables["definitions"], tc.target)

	// 2. Whole project (cold cache).
	wholeView := newLangFixture(entries)
	wholeView.allowFiles = true
	wholeCache := NewCacheWithBudget(nil)
	defer wholeCache.Close()
	wholeSrc := NewSourceWithBudget(wholeCache, wholeView, declParser{}, wholeCache.memory.external)
	defer wholeSrc.Close()

	wholeSnap, err := wholeSrc.Load(t.Context(), []string{"definitions"})
	if err != nil {
		t.Fatalf("whole Load: %v", err)
	}
	wholeDefs := definitionsForPath(wholeSnap.Tables["definitions"], tc.target)

	// 3. Folder prefix (cold cache).
	folderView := newLangFixture(entries)
	folderView.allowFiles = true
	folderCache := NewCacheWithBudget(nil)
	defer folderCache.Close()
	folderSrc := NewSourceWithBudget(folderCache, folderView, declParser{}, folderCache.memory.external)
	defer folderSrc.Close()

	folderSnap, err := folderSrc.LoadPrefix(t.Context(), []string{"definitions"}, tc.folderPrefix)
	if err != nil {
		t.Fatalf("folder LoadPrefix(%q): %v", tc.folderPrefix, err)
	}
	folderDefs := definitionsForPath(folderSnap.Tables["definitions"], tc.target)

	// 4. Warm exact path after whole project is already loaded on the same source & cache.
	wholeView.opened = nil
	wholeView.markerProbes = nil
	warmPathSnap, err := wholeSrc.LoadPath(t.Context(), []string{"definitions"}, tc.target)
	if err != nil {
		t.Fatalf("warm LoadPath(%q): %v", tc.target, err)
	}
	if len(wholeView.opened) != 0 || len(wholeView.markerProbes) != 0 {
		t.Fatalf("warm LoadPath made unexpected calls: FilesAt=%v markers=%v", wholeView.opened, wholeView.markerProbes)
	}
	warmPathDefs := definitionsForPath(warmPathSnap.Tables["definitions"], tc.target)

	// 5. Warm exact path on a fresh source sharing the warm declaration cache.
	sharedWarmView := newLangFixture(entries)
	sharedWarmSrc := NewSourceWithBudget(wholeCache, sharedWarmView, declParser{}, wholeCache.memory.external)
	defer sharedWarmSrc.Close()
	sharedWarmSnap, err := sharedWarmSrc.LoadPath(t.Context(), []string{"definitions"}, tc.target)
	if err != nil {
		t.Fatalf("shared-cache warm LoadPath(%q): %v", tc.target, err)
	}
	sharedWarmDefs := definitionsForPath(sharedWarmSnap.Tables["definitions"], tc.target)

	// Verify expected qualified function name and exact row + ID equality everywhere.
	foundQual := false
	for _, row := range wholeDefs {
		if row[1] == "f" && row[2] == tc.wantQual && row[3] == "function" {
			foundQual = true
		}
	}
	if !foundQual {
		t.Fatalf("whole-project definitions = %v, want function f with qualified %q", wholeDefs, tc.wantQual)
	}
	for label, got := range map[string][][]any{
		"cold_exact_path":        coldPathDefs,
		"folder_prefix":          folderDefs,
		"warm_exact_path":        warmPathDefs,
		"shared_cache_warm_path": sharedWarmDefs,
	} {
		if !reflect.DeepEqual(got, wholeDefs) {
			t.Fatalf("%s definitions differ from whole project:\n got:  %v\n want: %v", label, got, wholeDefs)
		}
	}
	if !slices.Equal(coldView.opened, []string{tc.target}) {
		t.Fatalf("cold LoadPath FilesAt calls = %v, want [%s]", coldView.opened, tc.target)
	}
	if !slices.Equal(coldView.markerProbes, tc.wantMarkerProbes) {
		t.Fatalf("cold LoadPath marker probes = %v, want %v", coldView.markerProbes, tc.wantMarkerProbes)
	}
}

func TestPartialWalkAndMaxFilesKeepKnownPythonPackageDefinitions(t *testing.T) {
	t.Run("intact_package_beside_unknown_folder_keeps_definitions", func(t *testing.T) {
		v := newLangFixture(map[string]struct{ lang, src string }{
			"bad/pkg/__init__.py":  {"python", ""},
			"bad/pkg/a.py":         {"python", "def f(): pass\n"},
			"good/pkg/__init__.py": {"python", ""},
			"good/pkg/b.py":        {"python", "def f(): pass\n"},
		})
		v.allowFiles = true
		v.partialFull = true
		v.partialAt["bad/pkg/__init__.py"] = true

		c := NewCacheWithBudget(nil)
		defer c.Close()
		src := NewSourceWithBudget(c, v, declParser{}, c.memory.external)
		defer src.Close()

		snap, err := src.Load(t.Context(), []string{"definitions"})
		if err != nil {
			t.Fatalf("Load(definitions): %v", err)
		}
		if defs := definitionsForPath(snap.Tables["definitions"], "bad/pkg/a.py"); len(defs) != 0 {
			t.Fatalf("bad/pkg/a.py definitions = %v, want 0", defs)
		}
		goodDefs := definitionsForPath(snap.Tables["definitions"], "good/pkg/b.py")
		found := false
		for _, row := range goodDefs {
			if row[1] == "f" && row[2] == "pkg.b.f" && row[3] == "function" {
				found = true
			}
		}
		if !found {
			t.Fatalf("good/pkg/b.py definitions = %v, want pkg.b.f", goodDefs)
		}
	})

	t.Run("project_at_max_files_keeps_known_python_definitions", func(t *testing.T) {
		entries := make(map[string]struct{ lang, src string }, MaxFiles)
		entries["src/pkg/__init__.py"] = struct{ lang, src string }{"python", ""}
		entries["src/pkg/core.py"] = struct{ lang, src string }{"python", "def f(): pass\n"}
		for i := range MaxFiles - 2 {
			entries[fmt.Sprintf("filler/f%05d.go", i)] = struct{ lang, src string }{"go", "package filler\n"}
		}
		v := newLangFixture(entries)
		v.allowFiles = true
		v.partialFull = true

		c := NewCacheWithBudget(nil)
		defer c.Close()
		src := NewSourceWithBudget(c, v, declParser{}, c.memory.external)
		defer src.Close()

		if _, err := src.Load(t.Context(), []string{"files"}); err != nil {
			t.Fatalf("Load(files) at MaxFiles: %v", err)
		}
		snap, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
		if err != nil {
			t.Fatalf("LoadPath(definitions) at MaxFiles: %v", err)
		}
		found := false
		for _, row := range definitionsForPath(snap.Tables["definitions"], "src/pkg/core.py") {
			if row[1] == "f" && row[2] == "pkg.core.f" && row[3] == "function" {
				found = true
			}
		}
		if !found {
			t.Fatalf("definitions at MaxFiles = %v, want pkg.core.f", snap.Tables["definitions"])
		}
	})
}

func TestLoadPathUnreadableParentMarkerIsIncompleteNotWrongName(t *testing.T) {
	for _, blocked := range []string{"src/pkg/__init__.py", "src/__init__.py"} {
		t.Run("blocked="+path.Dir(blocked), func(t *testing.T) {
			v := newLangFixture(map[string]struct{ lang, src string }{
				"src/pkg/__init__.py": {"python", ""},
				"src/pkg/core.py":     {"python", "def f(): pass\n"},
			})
			v.partialAt[blocked] = true

			c := NewCacheWithBudget(nil)
			defer c.Close()
			src := NewSourceWithBudget(c, v, declParser{}, c.memory.external)
			defer src.Close()

			snap, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
			if err != nil {
				t.Fatalf("LoadPath with unreadable parent marker: %v", err)
			}
			if defs := snap.Tables["definitions"]; len(defs) != 0 {
				t.Fatalf("unreadable parent marker emitted definitions %v, want 0 (incomplete, not wrong name)", defs)
			}
			hasIncomplete := false
			for _, row := range snap.Tables["coverage"] {
				if row[1] == "definitions" && row[2] == int64(0) {
					hasIncomplete = true
				}
			}
			if !hasIncomplete {
				t.Fatalf("coverage = %v, want complete=0 for definitions", snap.Tables["coverage"])
			}
			hasDiag := false
			for _, row := range snap.Tables["diagnostics"] {
				if row[0] == "inventory_partial" {
					hasDiag = true
				}
			}
			if !hasDiag {
				t.Fatalf("diagnostics = %v, want inventory_partial", snap.Tables["diagnostics"])
			}

			// Once a full inventory succeeds, a later LoadPath returns the real qualified name.
			delete(v.partialAt, blocked)
			v.allowFiles = true
			if _, err := src.Load(t.Context(), []string{"files"}); err != nil {
				t.Fatalf("Load(files): %v", err)
			}
			after, err := src.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
			if err != nil {
				t.Fatalf("LoadPath after full Load: %v", err)
			}
			found := false
			for _, row := range after.Tables["definitions"] {
				if row[1] == "f" && row[2] == "pkg.core.f" {
					found = true
				}
			}
			if !found {
				t.Fatalf("definitions after full Load = %v, want pkg.core.f", after.Tables["definitions"])
			}
		})
	}
}

// callDeclParser emits two functions `f` and `g` where `g` calls `f`, so both
// definitions and calls projections exercise module naming.
type callDeclParser struct{}

func (callDeclParser) Version() string { return "call-decl-test-v1" }

func (callDeclParser) Parse(_ context.Context, _ File, _ []byte) (Syntax, error) {
	// Matches "def f(): pass\ndef g(): return f()\n" (34 bytes).
	return Syntax{
		Nodes: []Node{
			{Kind: "module", Line: 1, Column: 1, Start: 0, End: 34, Parent: -1},
			{Kind: "function_definition", Line: 1, Column: 1, Start: 0, End: 13, Parent: 0},
			{Kind: "function_definition", Line: 2, Column: 1, Start: 14, End: 33, Parent: 0},
			{Kind: "call", Line: 2, Column: 17, Start: 30, End: 33, Parent: 2},
			{Kind: "identifier", Line: 2, Column: 17, Start: 30, End: 31, Parent: 3},
			{Kind: "argument_list", Line: 2, Column: 18, Start: 31, End: 33, Parent: 3},
		},
		Declarations: []Declaration{
			{Kind: "function", Name: "f", Start: 0, End: 13},
			{Kind: "function", Name: "g", Start: 14, End: 33},
		},
	}, nil
}

func TestUnknownPackageMarkerExcludedAcrossAllLoadPathsAndThreshold(t *testing.T) {
	const pySrc = "def f(): pass\ndef g(): return f()\n"
	for _, unaffected := range []int{30, 31} {
		total := unaffected + 1
		t.Run(fmt.Sprintf("files=%d", total), func(t *testing.T) {
			entries := make(map[string]struct{ lang, src string }, total+1)
			entries["src/pkg/__init__.py"] = struct{ lang, src string }{"python", ""}
			entries["src/pkg/core.py"] = struct{ lang, src string }{"python", pySrc}
			for i := range unaffected {
				entries[fmt.Sprintf("unaffected/m%02d.py", i)] = struct{ lang, src string }{"python", pySrc}
			}
			newView := func() *langFixture {
				v := newLangFixture(entries)
				v.allowFiles = true
				delete(v.files, "src/pkg/__init__.py")
				v.partialAt["src/pkg/__init__.py"] = true
				return v
			}
			hasPartialDiag := func(diags [][]any, rel, filePath string) bool {
				for _, row := range diags {
					if row[0] == "inventory_partial" && row[diagnosticRelation] == rel && row[4] == filePath {
						return true
					}
				}
				return false
			}

			// 1. Exact path
			c := NewCacheWithBudget(nil)
			defer c.Close()
			exactSrc := NewSourceWithBudget(c, newView(), callDeclParser{}, c.memory.external)
			defer exactSrc.Close()
			exactSnap, err := exactSrc.LoadPath(t.Context(), []string{"definitions"}, "src/pkg/core.py")
			if err != nil {
				t.Fatalf("LoadPath: %v", err)
			}
			if defs := definitionsForPath(exactSnap.Tables["definitions"], "src/pkg/core.py"); len(defs) != 0 {
				t.Fatalf("LoadPath emitted definitions for unknown-package file: %v", defs)
			}
			if !hasPartialDiag(exactSnap.Tables["diagnostics"], "definitions", "src/pkg/core.py") {
				t.Fatalf("LoadPath diagnostics = %v, want inventory_partial for src/pkg/core.py", exactSnap.Tables["diagnostics"])
			}

			// 2. Prefix
			prefixSrc := NewSourceWithBudget(c, newView(), callDeclParser{}, c.memory.external)
			defer prefixSrc.Close()
			prefixSnap, err := prefixSrc.LoadPrefix(t.Context(), []string{"definitions"}, "src/pkg/")
			if err != nil {
				t.Fatalf("LoadPrefix: %v", err)
			}
			if defs := definitionsForPath(prefixSnap.Tables["definitions"], "src/pkg/core.py"); len(defs) != 0 {
				t.Fatalf("LoadPrefix emitted definitions for unknown-package file: %v", defs)
			}
			if !hasPartialDiag(prefixSnap.Tables["diagnostics"], "definitions", "src/pkg/core.py") {
				t.Fatalf("LoadPrefix diagnostics = %v, want inventory_partial for src/pkg/core.py", prefixSnap.Tables["diagnostics"])
			}

			// 3. Wide (definitions + calls)
			wideSrc := NewSourceWithBudget(c, newView(), callDeclParser{}, c.memory.external)
			defer wideSrc.Close()
			wideSnap, err := wideSrc.Load(t.Context(), []string{"definitions", "calls"})
			if err != nil {
				t.Fatalf("Load(definitions, calls): %v", err)
			}
			if defs := definitionsForPath(wideSnap.Tables["definitions"], "src/pkg/core.py"); len(defs) != 0 {
				t.Fatalf("wide Load emitted definitions for unknown-package file: %v", defs)
			}
			for _, row := range wideSnap.Tables["calls"] {
				if row[2] == "src/pkg/core.py" {
					t.Fatalf("wide Load emitted call for unknown-package file: %v", row)
				}
			}
			if !hasPartialDiag(wideSnap.Tables["diagnostics"], "definitions", "src/pkg/core.py") {
				t.Fatalf("wide Load diagnostics = %v, want inventory_partial for definitions on src/pkg/core.py", wideSnap.Tables["diagnostics"])
			}
			if !hasPartialDiag(wideSnap.Tables["diagnostics"], "calls", "src/pkg/core.py") {
				t.Fatalf("wide Load diagnostics = %v, want inventory_partial for calls on src/pkg/core.py", wideSnap.Tables["diagnostics"])
			}
			for i := range unaffected {
				p := fmt.Sprintf("unaffected/m%02d.py", i)
				if defs := definitionsForPath(wideSnap.Tables["definitions"], p); len(defs) == 0 {
					t.Fatalf("wide Load dropped unaffected file %s", p)
				}
			}

			// 4. LoadCallee
			calleeSrc := NewSourceWithBudget(c, newView(), callDeclParser{}, c.memory.external)
			defer calleeSrc.Close()
			for _, guessed := range []string{"src.pkg.core.f", "pkg.core.f"} {
				calleeSnap, err := calleeSrc.LoadCallee(t.Context(), []string{"calls"}, guessed)
				if err != nil {
					t.Fatalf("LoadCallee(%q): %v", guessed, err)
				}
				for _, row := range calleeSnap.Tables["calls"] {
					if row[2] == "src/pkg/core.py" {
						t.Fatalf("LoadCallee(%q) emitted call for unknown-package file: %v", guessed, row)
					}
				}
				if !hasPartialDiag(calleeSnap.Tables["diagnostics"], "calls", "src/pkg/core.py") {
					t.Fatalf("LoadCallee(%q) diagnostics = %v, want inventory_partial for src/pkg/core.py", guessed, calleeSnap.Tables["diagnostics"])
				}
			}
			okCalleeSnap, err := calleeSrc.LoadCallee(t.Context(), []string{"calls"}, "unaffected.m00.f")
			if err != nil {
				t.Fatalf("LoadCallee(unaffected.m00.f): %v", err)
			}
			foundUnaffectedCall := false
			for _, row := range okCalleeSnap.Tables["calls"] {
				if row[2] == "unaffected/m00.py" && row[callCallee] == "unaffected.m00.f" {
					foundUnaffectedCall = true
				}
			}
			if !foundUnaffectedCall {
				t.Fatalf("LoadCallee(unaffected.m00.f) calls = %v, want call from unaffected/m00.py", okCalleeSnap.Tables["calls"])
			}
		})
	}
}
