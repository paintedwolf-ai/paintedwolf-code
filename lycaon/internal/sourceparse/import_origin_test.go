package sourceparse

import (
	"fmt"
	"testing"
)

type importOriginLayoutCase struct {
	name           string
	files          workspace
	callerPath     string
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

func TestImportOriginsAndRelativeResolutionTable(t *testing.T) {
	for _, tc := range importOriginLayoutCases() {
		for _, n := range []int{8, 32} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, n), func(t *testing.T) {
				w := workspace{}
				for k, v := range tc.files {
					w[k] = v
				}
				pad(w, n)
				c := managed(t, w)

				gotImport := anyStatus(t, c, fmt.Sprintf(
					"SELECT module, COALESCE(alias, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='%s'",
					tc.callerPath,
				))
				if gotImport != tc.wantImportRow {
					t.Errorf("imports = %q, want %q", gotImport, tc.wantImportRow)
				}

				gotEdges := anyStatus(t, c, fmt.Sprintf(
					"SELECT count(*) FROM edges e JOIN imports i ON e.evidence_id = i.id WHERE i.path='%s' AND e.kind='imports' AND e.certainty='proven'",
					tc.callerPath,
				))
				if want := fmt.Sprintf("%d\n", tc.wantImportEdge); gotEdges != want {
					t.Errorf("proven import edges = %q, want %q", gotEdges, want)
				}

				gotCalls := anyStatus(t, c, fmt.Sprintf(
					"SELECT count(*) FROM calls WHERE path='%s'",
					tc.callerPath,
				))
				if want := fmt.Sprintf("%d\n", tc.wantCalls); gotCalls != want {
					t.Errorf("calls = %q, want %q", gotCalls, want)
				}

				gotGap := anyStatus(t, c, fmt.Sprintf(
					"SELECT count(*) FROM diagnostics WHERE path='%s' AND relation='imports'",
					tc.callerPath,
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
