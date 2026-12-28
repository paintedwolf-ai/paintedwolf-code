package sourceparse

import (
	"fmt"
	"testing"
)

type importOriginLayoutCase struct {
	name           string
	files          workspace
	callerPath     string
	pathPrefix     string
	wantImportRow  string
	wantImportEdge int
	wantCalls      int
	wantImportGap  bool
}

func importOriginLayoutCases() []importOriginLayoutCase {
	return []importOriginLayoutCase{
		{
			name: "other_file_left_out_python",
			files: workspace{
				"a/pkg/__init__.py": "",
				"a/pkg/core.py":     "def f(): return 1\n",
				"b/pkg/__init__.py": "",
				"b/pkg/core.py":     "def f(:\n", // malformed -> omitted
				"consumer.py":       "from pkg.core import f\ndef h(): return f()\n",
			},
			callerPath:     "consumer.py",
			wantImportRow:  "pkg.core|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "other_file_left_out_javascript",
			files: workspace{
				"util.js":     "export function f() { return 1; }\n",
				"util.ts":     "export function f( { return 2; }\n", // malformed -> omitted
				"consumer.js": "import { f } from './util';\nexport function h() { return f(); }\n",
			},
			callerPath:     "consumer.js",
			wantImportRow:  "util|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "unrelated_file_left_out_python",
			files: workspace{
				"a/pkg/__init__.py": "",
				"a/pkg/core.py":     "def f(): return 1\n",
				"unrelated.py":      "def broken(:\n", // malformed -> omitted
				"consumer.py":       "from pkg.core import f\ndef h(): return f()\n",
			},
			callerPath:     "consumer.py",
			wantImportRow:  "pkg.core|f|a/pkg/core.py|resolved\n",
			wantImportEdge: 1,
			wantCalls:      1,
			wantImportGap:  false,
		},
		{
			name: "two_packages_same_name_with_sibling",
			files: workspace{
				"a/pkg/__init__.py": "",
				"a/pkg/core.py":     "def f(): return 1\n",
				"a/pkg/mod.py":      "from .core import f\ndef g(): return f()\n",
				"b/pkg/__init__.py": "",
				"b/pkg/core.py":     "def f(): return 2\n",
			},
			callerPath:     "a/pkg/mod.py",
			wantImportRow:  "pkg.core|f|a/pkg/core.py|resolved\n",
			wantImportEdge: 1,
			wantCalls:      1,
			wantImportGap:  false,
		},
		{
			name: "two_packages_same_name_with_sibling_submodule",
			files: workspace{
				"a/pkg/__init__.py": "",
				"a/pkg/core.py":     "def f(): return 1\n",
				"a/pkg/mod.py":      "from . import core\ndef g(): return core.f()\n",
				"b/pkg/__init__.py": "",
				"b/pkg/core.py":     "def f(): return 2\n",
			},
			callerPath:     "a/pkg/mod.py",
			wantImportRow:  "pkg|core|a/pkg/__init__.py|resolved\n",
			wantImportEdge: 1,
			wantCalls:      1,
			wantImportGap:  false,
		},
		{
			name: "two_packages_same_name_without_sibling",
			files: workspace{
				"a/pkg/__init__.py": "",
				"a/pkg/mod.py":      "from .core import f\ndef g(): return f()\n",
				"b/pkg/__init__.py": "",
				"b/pkg/core.py":     "def f(): return 2\n",
			},
			callerPath:     "a/pkg/mod.py",
			wantImportRow:  "pkg.core|f||unresolved\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "dotdot_over_two_levels_with_same_name_other_package",
			files: workspace{
				"a/pkg/__init__.py":          "",
				"a/pkg/core.py":              "def f(): return 1\n",
				"a/pkg/sub/__init__.py":      "",
				"a/pkg/sub/deep/__init__.py": "",
				"a/pkg/sub/deep/mod.py":      "from ...core import f\ndef g(): return f()\n",
				"b/pkg/__init__.py":          "",
				"b/pkg/core.py":              "def f(): return 2\n",
			},
			callerPath:     "a/pkg/sub/deep/mod.py",
			wantImportRow:  "pkg.core|f|a/pkg/core.py|resolved\n",
			wantImportEdge: 1,
			wantCalls:      1,
			wantImportGap:  false,
		},
		{
			name: "dotdot_over_two_levels_without_target",
			files: workspace{
				"a/pkg/__init__.py":          "",
				"a/pkg/sub/__init__.py":      "",
				"a/pkg/sub/deep/__init__.py": "",
				"a/pkg/sub/deep/mod.py":      "from ...core import f\ndef g(): return f()\n",
				"b/pkg/__init__.py":          "",
				"b/pkg/core.py":              "def f(): return 2\n",
			},
			callerPath:     "a/pkg/sub/deep/mod.py",
			wantImportRow:  "pkg.core|f||unresolved\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
	}
}

func packageImportOriginCases() []importOriginLayoutCase {
	return []importOriginLayoutCase{
		{
			name: "kotlin_complete",
			files: workspace{
				"a/A.kt": "package com.foo\nfun f() = 1\n",
				"a/M.kt": "import com.foo.f\nfun g() = f()\n",
			},
			callerPath:     "a/M.kt",
			wantImportRow:  "com.foo|f|a/A.kt|resolved\n",
			wantImportEdge: 1,
			wantCalls:      1,
			wantImportGap:  false,
		},
		{
			name: "kotlin_package_split_one_malformed",
			files: workspace{
				"a/A.kt": "package com.foo\nfun f() = 1\n",
				"a/B.kt": "package com.foo\nfun broken(\n",
				"a/M.kt": "import com.foo.f\nfun g() = f()\n",
			},
			callerPath:     "a/M.kt",
			wantImportRow:  "com.foo|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "kotlin_two_folders_unfiltered",
			files: workspace{
				"a/A.kt": "package com.foo\nfun f() = 1\n",
				"a/M.kt": "import com.foo.f\nfun g() = f()\n",
				"b/B.kt": "package com.foo\nfun f() = 2\n",
			},
			callerPath:     "a/M.kt",
			wantImportRow:  "com.foo|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "kotlin_two_folders_limited_to_one_folder",
			files: workspace{
				"a/A.kt": "package com.foo\nfun f() = 1\n",
				"a/M.kt": "import com.foo.f\nfun g() = f()\n",
				"b/B.kt": "package com.foo\nfun f() = 2\n",
			},
			callerPath:     "a/M.kt",
			pathPrefix:     "a/",
			wantImportRow:  "com.foo|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "java_static_complete",
			files: workspace{
				"a/B.java": "package pkg; public class B { public static int f() { return 1; } }\n",
				"a/M.java": "import static pkg.B.f; class M { int g() { return f(); } }\n",
			},
			callerPath:     "a/M.java",
			wantImportRow:  "pkg.B|f|a/B.java|resolved\n",
			wantImportEdge: 1,
			wantCalls:      1,
			wantImportGap:  false,
		},
		{
			name: "java_static_package_split_one_malformed",
			files: workspace{
				"a/B.java":     "package pkg; public class B { public static int f() { return 1; } }\n",
				"a/Other.java": "package pkg; public class B { public static int broken( }\n",
				"a/M.java":     "import static pkg.B.f; class M { int g() { return f(); } }\n",
			},
			callerPath:     "a/M.java",
			wantImportRow:  "pkg.B|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "java_static_two_folders_unfiltered",
			files: workspace{
				"a/B.java": "package pkg; public class B { public static int f() { return 1; } }\n",
				"a/M.java": "import static pkg.B.f; class M { int g() { return f(); } }\n",
				"b/B.java": "package pkg; public class B { public static int f() { return 2; } }\n",
			},
			callerPath:     "a/M.java",
			wantImportRow:  "pkg.B|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "java_static_two_folders_limited_to_one_folder",
			files: workspace{
				"a/B.java": "package pkg; public class B { public static int f() { return 1; } }\n",
				"a/M.java": "import static pkg.B.f; class M { int g() { return f(); } }\n",
				"b/B.java": "package pkg; public class B { public static int f() { return 2; } }\n",
			},
			callerPath:     "a/M.java",
			pathPrefix:     "a/",
			wantImportRow:  "pkg.B|f||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
		{
			name: "go_qualified_call_complete",
			files: workspace{
				"example/b/a.go": "package b\nfunc F() int { return 1 }\n",
				"m.go":           "package m\nimport b \"example/b\"\nfunc g() int { return b.F() }\n",
			},
			callerPath:     "m.go",
			wantImportRow:  "example.b|b|example/b/a.go|resolved\n",
			wantImportEdge: 1,
			wantCalls:      1,
			wantImportGap:  false,
		},
		{
			name: "go_qualified_call_one_file_malformed",
			files: workspace{
				"example/b/a.go":   "package b\nfunc F() int { return 1 }\n",
				"example/b/bad.go": "package b\nfunc Broken(\n",
				"m.go":             "package m\nimport b \"example/b\"\nfunc g() int { return b.F() }\n",
			},
			callerPath:     "m.go",
			wantImportRow:  "example.b|b||ambiguous\n",
			wantImportEdge: 0,
			wantCalls:      0,
			wantImportGap:  true,
		},
	}
}

func TestImportOriginsAndRelativeResolutionTable(t *testing.T) {
	cases := append(importOriginLayoutCases(), packageImportOriginCases()...)
	for _, tc := range cases {
		for _, n := range []int{8, 32} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, n), func(t *testing.T) {
				w := workspace{}
				for k, v := range tc.files {
					w[k] = v
				}
				pad(w, n)
				c := managed(t, w)

				wherePath := fmt.Sprintf("path='%s'", tc.callerPath)
				whereImportPath := fmt.Sprintf("i.path='%s'", tc.callerPath)
				if tc.pathPrefix != "" {
					wherePath = fmt.Sprintf("path LIKE '%s%%' AND path='%s'", tc.pathPrefix, tc.callerPath)
					whereImportPath = fmt.Sprintf("i.path LIKE '%s%%' AND i.path='%s'", tc.pathPrefix, tc.callerPath)
				}

				gotImport := anyStatus(t, c, fmt.Sprintf(
					"SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE %s",
					wherePath,
				))
				if gotImport != tc.wantImportRow {
					t.Errorf("imports = %q, want %q", gotImport, tc.wantImportRow)
				}

				gotEdges := anyStatus(t, c, fmt.Sprintf(
					"SELECT count(*) FROM edges e JOIN imports i ON e.evidence_id = i.id WHERE %s AND e.kind='imports' AND e.certainty='proven'",
					whereImportPath,
				))
				if want := fmt.Sprintf("%d\n", tc.wantImportEdge); gotEdges != want {
					t.Errorf("proven import edges = %q, want %q", gotEdges, want)
				}

				gotCalls := anyStatus(t, c, fmt.Sprintf(
					"SELECT count(*) FROM calls WHERE %s",
					wherePath,
				))
				if want := fmt.Sprintf("%d\n", tc.wantCalls); gotCalls != want {
					t.Errorf("calls = %q, want %q", gotCalls, want)
				}

				gotGap := anyStatus(t, c, fmt.Sprintf(
					"SELECT count(*) FROM diagnostics WHERE %s AND relation='imports' AND reason IN ('ambiguous_import', 'unresolved_import')",
					wherePath,
				))
				if tc.wantImportGap && gotGap == "0\n" {
					t.Errorf("expected imports diagnostic gap for %s, got 0", tc.callerPath)
				}
				if !tc.wantImportGap && gotGap != "0\n" {
					t.Errorf("unexpected imports diagnostic gap for %s: %q", tc.callerPath, gotGap)
				}
			})
		}
	}
}

func TestCompactMalformedRelativeCandidate(t *testing.T) {
	for _, n := range []int{8, 32} {
		t.Run(fmt.Sprintf("files_%d", n), func(t *testing.T) {
			makeWorkspace := func() workspace {
				w := workspace{
					"pkg/__init__.py":      "",
					"pkg/core.py":          "def f(): return 1\n",
					"pkg/core/__init__.py": "def broken(:\n",
					"pkg/mod.py":           "from .core import f\ndef g(): return f()\n",
				}
				pad(w, n)
				return w
			}

			t.Run("calls_alone", func(t *testing.T) {
				c := managed(t, makeWorkspace())
				if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='pkg/mod.py'"); got != "0\n" {
					t.Errorf("calls alone = %q, want 0", got)
				}
			})

			t.Run("calls_with_imports", func(t *testing.T) {
				c := managed(t, makeWorkspace())
				if got := anyStatus(t, c, "SELECT count(*) FROM calls c JOIN imports i ON c.path = i.path WHERE c.path='pkg/mod.py'"); got != "0\n" {
					t.Errorf("calls with imports = %q, want 0", got)
				}
				if got := anyStatus(t, c, "SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='pkg/mod.py'"); got != "pkg.core|f||ambiguous\n" {
					t.Errorf("imports = %q, want pkg.core|f||ambiguous", got)
				}
			})

			t.Run("calls_by_function_name", func(t *testing.T) {
				c := managed(t, makeWorkspace())
				if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE callee='pkg.core.f'"); got != "0\n" {
					t.Errorf("calls by callee = %q, want 0", got)
				}
			})
		})
	}
}

func TestWebImportSpecifiersResolveByPathOnly(t *testing.T) {
	t.Run("bare_react_does_not_match_root_react_js", func(t *testing.T) {
		w := workspace{
			"react.js": "export default function R() { return 1; }\nexport function f() { return 2; }\n",
			"bare.js":  "import R, { f } from 'react';\nimport * as ns from 'react';\nexport { f as ref } from 'react';\nexport function run() { return R() + f() + ns.f(); }\n",
			"rel.js":   "import R, { f } from './react';\nexport function run() { return R() + f(); }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT count(*) FROM imports WHERE path='bare.js' AND resolution='resolved'"); got != "0\n" {
			t.Errorf("bare react resolved imports = %q, want 0", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM edges e JOIN imports i ON e.evidence_id = i.id WHERE i.path='bare.js' AND e.kind='imports'"); got != "0\n" {
			t.Errorf("bare react import edges = %q, want 0", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='bare.js'"); got != "0\n" {
			t.Errorf("bare react calls = %q, want 0", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='bare.js' AND relation='imports' AND reason='unresolved_import'"); got == "0\n" {
			t.Errorf("bare react expected unresolved_import gap, got 0")
		}
		if got := anyStatus(t, c, "SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='rel.js' ORDER BY alias"); got != "react|R|react.js|resolved\nreact|f|react.js|resolved\n" {
			t.Errorf("relative ./react imports = %q", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='rel.js'"); got != "2\n" {
			t.Errorf("relative ./react calls = %q, want 2", got)
		}
	})

	t.Run("dotted_filename_does_not_match_slash_path", func(t *testing.T) {
		w := workspace{
			"ui/button.js": "export default function Button() { return 1; }\nexport function render() { return 2; }\n",
			"app.js":       "import Button, { render } from './ui.button.js';\nexport function run() { return Button() + render(); }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT count(*) FROM imports WHERE path='app.js' AND resolution='resolved'"); got != "0\n" {
			t.Errorf("./ui.button.js resolved imports = %q, want 0", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM edges e JOIN imports i ON e.evidence_id = i.id WHERE i.path='app.js' AND e.kind='imports'"); got != "0\n" {
			t.Errorf("./ui.button.js import edges = %q, want 0", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='app.js'"); got != "0\n" {
			t.Errorf("./ui.button.js calls = %q, want 0", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='app.js' AND relation='imports' AND reason='unresolved_import'"); got == "0\n" {
			t.Errorf("./ui.button.js expected unresolved_import gap, got 0")
		}
	})
}

func TestGoRootAndSubfolderMalformedSibling(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
	}{
		{name: "root", prefix: ""},
		{name: "subfolder", prefix: "sub/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := workspace{
				tc.prefix + "good.go":   "package p\nfunc F() int { return 1 }\nfunc g() int { return F() }\n",
				tc.prefix + "broken.go": "package p\nfunc F(\n",
			}
			c := managed(t, w)
			if got := anyStatus(t, c, fmt.Sprintf("SELECT count(*) FROM calls WHERE path='%sgood.go'", tc.prefix)); got != "0\n" {
				t.Errorf("%s calls = %q, want 0", tc.name, got)
			}
		})
	}
}

func TestQueryOrderPreservesExcludedFilesInExtend(t *testing.T) {
	w := workspace{
		"a/A.kt": "package com.foo\nfun f() = 1\n",
		"a/M.kt": "import com.foo.f\nfun g() = f()\n",
		"b/B.kt": "package com.foo\nfun f() = 2\n",
	}
	qCalls := "SELECT count(*) FROM calls WHERE path LIKE 'a/%';"
	qImports := "SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path LIKE 'a/%';"
	qDefs := "SELECT count(*) FROM definitions WHERE path LIKE 'a/%';"
	qNodes := "SELECT count(*) FROM nodes WHERE path='a/A.kt';"

	fresh := openSession(t, w)
	defer fresh.close()
	freshCalls := fresh.run(1<<40, qCalls).rows
	freshImports := fresh.run(1<<40, qImports).rows

	// Order 1: folder-scoped definitions builds s.live with prefix="a/", then
	// a single-file nodes query populates s.paths (trimmable=false), then
	// folder-scoped calls and imports extend s.live in place.
	s1 := openSession(t, w)
	defer s1.close()
	r1 := s1.run(1<<40, qDefs, qNodes, qCalls, qImports)
	order1Calls := r1.perStatement[2]
	order1Imports := r1.perStatement[3]

	// Order 2: folder-scoped calls first, then definitions, then nodes, then imports.
	s2 := openSession(t, w)
	defer s2.close()
	r2 := s2.run(1<<40, qCalls, qDefs, qNodes, qImports)
	order2Calls := r2.perStatement[0]
	order2Imports := r2.perStatement[3]

	if len(freshCalls) != 1 || freshCalls[0] != "0" || len(order1Calls) != 1 || order1Calls[0] != "0" || len(order2Calls) != 1 || order2Calls[0] != "0" {
		t.Errorf("calls differed by order: fresh=%v order1=%v order2=%v (want [0])", freshCalls, order1Calls, order2Calls)
	}
	wantImp := "com.foo|f||ambiguous"
	if len(freshImports) != 1 || freshImports[0] != wantImp || len(order1Imports) != 1 || order1Imports[0] != wantImp || len(order2Imports) != 1 || order2Imports[0] != wantImp {
		t.Errorf("imports differed by order: fresh=%v order1=%v order2=%v (want [%s])", freshImports, order1Imports, order2Imports, wantImp)
	}
}

func TestGoDirectoryWithDotDoesNotCollideWithSlash(t *testing.T) {
	t.Run("dot_dir_alone", func(t *testing.T) {
		w := workspace{
			"example.b/lib.go": "package b\nfunc F() int { return 1 }\n",
			"m.go":             "package m\nimport b \"example/b\"\nfunc g() int { return b.F() }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='m.go'"); got != "example.b|b||unresolved\n" {
			t.Errorf("imports = %q, want example.b|b||unresolved", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='m.go'"); got != "0\n" {
			t.Errorf("calls = %q, want 0", got)
		}
	})

	t.Run("dot_dir_beside_slash_dir", func(t *testing.T) {
		w := workspace{
			"example.b/lib.go": "package b\nfunc F() int { return 1 }\n",
			"example/b/lib.go": "package b\nfunc F() int { return 2 }\n",
			"m.go":             "package m\nimport b \"example/b\"\nfunc g() int { return b.F() }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='m.go'"); got != "example.b|b|example/b/lib.go|resolved\n" {
			t.Errorf("imports = %q, want example.b|b|example/b/lib.go|resolved", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='m.go'"); got != "1\n" {
			t.Errorf("calls = %q, want 1", got)
		}
	})
}

func TestWebFolderSpecifiersResolveOnlyIndexFiles(t *testing.T) {
	cases := []struct {
		name       string
		importer   string
		spec       string
		sibling    string
		indexFile  string
		wantModule string
	}{
		{
			name:       "trailing_slash",
			importer:   "app.js",
			spec:       "./widgets/",
			sibling:    "widgets.js",
			indexFile:  "widgets/index.js",
			wantModule: "widgets",
		},
		{
			name:       "dot",
			importer:   "src/app.js",
			spec:       ".",
			sibling:    "src.js",
			indexFile:  "src/index.js",
			wantModule: "src",
		},
		{
			name:       "dot_slash",
			importer:   "src/app.js",
			spec:       "./",
			sibling:    "src.js",
			indexFile:  "src/index.js",
			wantModule: "src",
		},
		{
			name:       "parent_dir",
			importer:   "src/sub/app.js",
			spec:       "..",
			sibling:    "src.js",
			indexFile:  "src/index.js",
			wantModule: "src",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/sibling_only", func(t *testing.T) {
			w := workspace{
				tc.sibling:  "export function f() { return 1; }\n",
				tc.importer: "import { f } from '" + tc.spec + "';\nexport function run() { return f(); }\n",
			}
			c := managed(t, w)
			wantImp := tc.wantModule + "|f||unresolved\n"
			if got := anyStatus(t, c, "SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='"+tc.importer+"'"); got != wantImp {
				t.Errorf("imports = %q, want %q", got, wantImp)
			}
			if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='"+tc.importer+"'"); got != "0\n" {
				t.Errorf("calls = %q, want 0", got)
			}
			if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='"+tc.importer+"' AND relation='imports' AND reason='unresolved_import'"); got != "1\n" {
				t.Errorf("unresolved_import gap = %q, want 1", got)
			}
		})

		t.Run(tc.name+"/index_beside_sibling", func(t *testing.T) {
			w := workspace{
				tc.sibling:   "export function f() { return 1; }\n",
				tc.indexFile: "export function f() { return 2; }\n",
				tc.importer:  "import { f } from '" + tc.spec + "';\nexport function run() { return f(); }\n",
			}
			c := managed(t, w)
			wantImp := tc.wantModule + "|f|" + tc.indexFile + "|resolved\n"
			if got := anyStatus(t, c, "SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='"+tc.importer+"'"); got != wantImp {
				t.Errorf("imports = %q, want %q", got, wantImp)
			}
			if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='"+tc.importer+"'"); got != "1\n" {
				t.Errorf("calls = %q, want 1", got)
			}
		})
	}
}

func TestGoPackageMembershipExcludesTestFilesFromProductionAndImports(t *testing.T) {
	t.Run("external_import_ignores_test_only_exported_symbols", func(t *testing.T) {
		for _, tc := range []struct {
			name, testPkg string
		}{
			{name: "in_package_test", testPkg: "pkg"},
			{name: "external_test_pkg", testPkg: "pkg_test"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := workspace{
					"pkg/prod.go":     "package pkg\nfunc Real() int { return 1 }\n",
					"pkg/foo_test.go": "package " + tc.testPkg + "\nfunc TestOnlyExport() int { return 2 }\n",
					"use/main.go":     "package use\nimport \"pkg\"\nfunc g() int { return pkg.TestOnlyExport() }\n",
				}
				c := managed(t, w)
				if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='use/main.go'"); got != "0\n" {
					t.Errorf("calls to test-only export = %q, want 0", got)
				}
				if got := anyStatus(t, c, "SELECT COALESCE(target_path, ''), resolution FROM imports WHERE path='use/main.go'"); got != "pkg/prod.go|resolved\n" {
					t.Errorf("imports = %q, want pkg/prod.go|resolved", got)
				}
			})
		}
	})

	t.Run("production_file_cannot_call_same_package_test_helper", func(t *testing.T) {
		w := workspace{
			"pkg/prod.go":      "package pkg\nfunc Run() int { return testHelper() }\n",
			"pkg/prod_test.go": "package pkg\nfunc testHelper() int { return 1 }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='pkg/prod.go'"); got != "0\n" {
			t.Errorf("production calls to test helper = %q, want 0", got)
		}
	})

	t.Run("in_package_test_calls_production_and_test_helpers", func(t *testing.T) {
		w := workspace{
			"pkg/prod.go":        "package pkg\nfunc internalHelper() int { return 1 }\n",
			"pkg/helper_test.go": "package pkg\nfunc testHelper() int { return 2 }\n",
			"pkg/prod_test.go":   "package pkg\nfunc runTest() int { return internalHelper() + testHelper() }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='pkg/prod_test.go'"); got != "2\n" {
			t.Errorf("in-package test calls = %q, want 2", got)
		}
	})

	t.Run("external_test_imports_production_not_sibling_tests", func(t *testing.T) {
		w := workspace{
			"pkg/prod.go":       "package pkg\nfunc Exported() int { return 1 }\n",
			"pkg/other_test.go": "package pkg\nfunc TestOnlyExport() int { return 2 }\n",
			"pkg/ext_test.go":   "package pkg_test\nimport \"pkg\"\nfunc a() int { return pkg.Exported() }\nfunc b() int { return pkg.TestOnlyExport() }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='pkg/ext_test.go'"); got != "pkg.a|pkg.Exported\n" {
			t.Errorf("external test calls = %q, want pkg.a|pkg.Exported", got)
		}
	})

	t.Run("production_file_with_test_suffix_package_name_is_importable", func(t *testing.T) {
		w := workspace{
			"helpers/prod.go": "package helpers_test\nfunc Exported() int { return 1 }\n",
			"caller/main.go":  "package caller\nimport ht \"helpers\"\nfunc g() int { return ht.Exported() }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT COALESCE(target_path, ''), resolution FROM imports WHERE path='caller/main.go'"); got != "helpers/prod.go|resolved\n" {
			t.Errorf("imports = %q, want helpers/prod.go|resolved", got)
		}
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='caller/main.go'"); got != "caller.g|helpers.Exported\n" {
			t.Errorf("calls = %q, want caller.g|helpers.Exported", got)
		}
	})

	t.Run("multi_file_production_calls_and_malformed_safeguard", func(t *testing.T) {
		w := workspace{
			"pkg/a.go": "package pkg\nfunc A() int { return B() }\n",
			"pkg/b.go": "package pkg\nfunc B() int { return 1 }\n",
		}
		c := managed(t, w)
		if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='pkg/a.go'"); got != "1\n" {
			t.Errorf("multi-file production calls = %q, want 1", got)
		}

		wBroken := workspace{
			"pkg/prod.go":   "package pkg\nfunc F() int { return 1 }\nfunc g() int { return F() }\n",
			"pkg/broken.go": "package pkg\nfunc F( {\n",
			"use/main.go":   "package use\nimport \"pkg\"\nfunc run() int { return pkg.F() }\n",
		}
		cBroken := managed(t, wBroken)
		if got := anyStatus(t, cBroken, "SELECT count(*) FROM calls WHERE path='pkg/prod.go'"); got != "0\n" {
			t.Errorf("local calls with malformed production sibling = %q, want 0", got)
		}
		if got := anyStatus(t, cBroken, "SELECT count(*) FROM calls WHERE path='use/main.go'"); got != "0\n" {
			t.Errorf("imported calls with malformed production file = %q, want 0", got)
		}
	})
}

func TestGoMalformedSiblingTestVsProductionIsolation(t *testing.T) {
	const malformedBytes = "package pkg\nfunc F( {\n"

	baseWorkspace := func(malformedPath string) workspace {
		return workspace{
			"pkg/prod.go":      "package pkg\nfunc F() int { return 1 }\nfunc ProdCaller() int { return F() }\n",
			"pkg/prod_test.go": "package pkg\nfunc TestCaller() int { return F() }\n",
			malformedPath:      malformedBytes,
			"use/main.go":      "package use\nimport \"pkg\"\nfunc ExtCaller() int { return pkg.F() }\n",
		}
	}

	t.Run("malformed_test_sibling_isolates_production_and_external_callers", func(t *testing.T) {
		c := managed(t, baseWorkspace("pkg/broken_test.go"))

		// Production caller resolves same-package call with no missing diagnostics.
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='pkg/prod.go'"); got != "pkg.ProdCaller|pkg.F\n" {
			t.Errorf("production calls = %q, want pkg.ProdCaller|pkg.F", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='pkg/prod.go' AND relation='calls'"); got != "0\n" {
			t.Errorf("production call diagnostics = %q, want 0", got)
		}

		// External caller resolves import and call with no missing diagnostics.
		if got := anyStatus(t, c, "SELECT COALESCE(target_path, ''), resolution FROM imports WHERE path='use/main.go'"); got != "pkg/prod.go|resolved\n" {
			t.Errorf("external imports = %q, want pkg/prod.go|resolved", got)
		}
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='use/main.go'"); got != "use.ExtCaller|pkg.F\n" {
			t.Errorf("external calls = %q, want use.ExtCaller|pkg.F", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='use/main.go' AND relation IN ('imports', 'calls')"); got != "0\n" {
			t.Errorf("external diagnostics = %q, want 0", got)
		}

		// Same-package test caller is withheld and records an incomplete_package diagnostic.
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='pkg/prod_test.go'"); got != "" {
			t.Errorf("same-package test calls = %q, want empty", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='pkg/prod_test.go' AND relation='calls' AND reason='incomplete_package'"); got != "1\n" {
			t.Errorf("same-package test incomplete_package diagnostics = %q, want 1", got)
		}
	})

	t.Run("identical_malformed_bytes_in_production_sibling_blocks_all_callers", func(t *testing.T) {
		c := managed(t, baseWorkspace("pkg/broken.go"))

		// Production caller is withheld and records an incomplete_package diagnostic.
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='pkg/prod.go'"); got != "" {
			t.Errorf("production calls = %q, want empty", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='pkg/prod.go' AND relation='calls' AND reason='incomplete_package'"); got != "1\n" {
			t.Errorf("production incomplete_package diagnostics = %q, want 1", got)
		}

		// External caller import is ambiguous, call is withheld, and ambiguous_import diagnostic is recorded.
		if got := anyStatus(t, c, "SELECT COALESCE(target_path, ''), resolution FROM imports WHERE path='use/main.go'"); got != "|ambiguous\n" {
			t.Errorf("external imports = %q, want |ambiguous", got)
		}
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='use/main.go'"); got != "" {
			t.Errorf("external calls = %q, want empty", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='use/main.go' AND relation='imports' AND reason='ambiguous_import'"); got != "1\n" {
			t.Errorf("external ambiguous_import diagnostics = %q, want 1", got)
		}

		// Same-package test caller is also withheld with an incomplete_package diagnostic.
		if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='pkg/prod_test.go'"); got != "" {
			t.Errorf("same-package test calls = %q, want empty", got)
		}
		if got := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='pkg/prod_test.go' AND relation='calls' AND reason='incomplete_package'"); got != "1\n" {
			t.Errorf("same-package test incomplete_package diagnostics = %q, want 1", got)
		}
	})
}
