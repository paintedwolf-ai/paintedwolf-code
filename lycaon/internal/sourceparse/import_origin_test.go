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
