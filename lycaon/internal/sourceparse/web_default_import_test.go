package sourceparse

import (
	"fmt"
	"strings"
	"testing"
)

func TestWebDefaultImportsAcrossGrammars(t *testing.T) {
	grammars := []struct {
		ext      string
		typeOnly bool
	}{
		{ext: ".js", typeOnly: false},
		{ext: ".jsx", typeOnly: false},
		{ext: ".ts", typeOnly: true},
	}

	for _, g := range grammars {
		t.Run(strings.TrimPrefix(g.ext, "."), func(t *testing.T) {
			t.Run("default_alone_named_function", func(t *testing.T) {
				w := workspace{
					"mod" + g.ext:      "export default function greet() { return 1; }\n",
					"consumer" + g.ext: "import React from './mod';\nexport function run() { return React(); }\n",
				}
				c := managed(t, w)
				gotImport := anyStatus(t, c, "SELECT module, COALESCE(local_name, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='consumer"+g.ext+"'")
				wantImport := fmt.Sprintf("mod|React|mod%s|resolved\n", g.ext)
				if gotImport != wantImport {
					t.Errorf("imports = %q, want %q", gotImport, wantImport)
				}
				gotCalls := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='consumer"+g.ext+"'")
				if want := "consumer.run|mod.greet\n"; gotCalls != want {
					t.Errorf("calls = %q, want %q", gotCalls, want)
				}
			})

			t.Run("default_alone_named_class", func(t *testing.T) {
				w := workspace{
					"mod" + g.ext:      "export default class Widget { static make() { return 1; } }\n",
					"consumer" + g.ext: "import Widget from './mod';\nexport function run() { return Widget.make(); }\n",
				}
				c := managed(t, w)
				gotImport := anyStatus(t, c, "SELECT module, COALESCE(local_name, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='consumer"+g.ext+"'")
				wantImport := fmt.Sprintf("mod|Widget|mod%s|resolved\n", g.ext)
				if gotImport != wantImport {
					t.Errorf("imports = %q, want %q", gotImport, wantImport)
				}
			})

			t.Run("default_arrow", func(t *testing.T) {
				c := managed(t, workspace{
					"mod" + g.ext:      "export default () => 1;\n",
					"consumer" + g.ext: "import React from './mod';\nexport function run() { return React(); }\n",
				})
				if got := anyStatus(t, c, "SELECT callee FROM calls WHERE path='consumer"+g.ext+"'"); got != "mod.default\n" {
					t.Errorf("default arrow target = %q", got)
				}
			})

			t.Run("default_alone_unprovable_export", func(t *testing.T) {
				w := workspace{
					"mod" + g.ext:      "export default choose ? one : two;\n",
					"consumer" + g.ext: "import React from './mod';\nexport function run() { return React(); }\n",
				}
				c := managed(t, w)
				gotImport := anyStatus(t, c, "SELECT module, COALESCE(local_name, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='consumer"+g.ext+"'")
				wantImport := fmt.Sprintf("mod|React|mod%s|resolved\n", g.ext)
				if gotImport != wantImport {
					t.Errorf("imports = %q, want %q", gotImport, wantImport)
				}
				if gotCalls := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='consumer"+g.ext+"'"); gotCalls != "0\n" {
					t.Errorf("unprovable default resolved calls = %q, want 0", gotCalls)
				}
				if gotUnres := anyStatus(t, c, "SELECT count(*) FROM unresolved_calls WHERE path='consumer"+g.ext+"' AND spelling='React'"); gotUnres != "1\n" {
					t.Errorf("unprovable default unresolved_calls = %q, want 1", gotUnres)
				}
			})

			t.Run("default_alone_external_unresolved", func(t *testing.T) {
				w := workspace{
					"consumer" + g.ext: "import React from 'react';\nexport function run() { return React(); }\n",
				}
				c := managed(t, w)
				gotImport := anyStatus(t, c, "SELECT module, COALESCE(local_name, ''), COALESCE(target_path, ''), resolution FROM imports WHERE path='consumer"+g.ext+"'")
				if want := "react|React||unresolved\n"; gotImport != want {
					t.Errorf("imports = %q, want %q", gotImport, want)
				}
				if gotGap := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='consumer"+g.ext+"' AND relation='imports'"); gotGap == "0\n" {
					t.Errorf("expected imports diagnostic gap for external default import")
				}
			})

			t.Run("default_with_named", func(t *testing.T) {
				w := workspace{
					"mod" + g.ext:      "export default function greet() { return 1; }\nexport function useState() { return 2; }\n",
					"consumer" + g.ext: "import React, { useState } from './mod';\nexport function run() { return React() + useState(); }\n",
				}
				c := managed(t, w)
				gotImports := anyStatus(t, c, "SELECT module, COALESCE(local_name, ''), resolution FROM imports WHERE path='consumer"+g.ext+"' ORDER BY local_name")
				if want := "mod|React|resolved\nmod|useState|resolved\n"; gotImports != want {
					t.Errorf("imports = %q, want %q", gotImports, want)
				}
				gotCalls := anyStatus(t, c, "SELECT callee FROM calls WHERE path='consumer"+g.ext+"' ORDER BY callee")
				if want := "mod.greet\nmod.useState\n"; gotCalls != want {
					t.Errorf("calls = %q, want %q", gotCalls, want)
				}
			})

			t.Run("default_with_namespace", func(t *testing.T) {
				w := workspace{
					"mod" + g.ext:      "export default function greet() { return 1; }\nexport function helper() { return 2; }\n",
					"consumer" + g.ext: "import React, * as ns from './mod';\nexport function run() { return React() + ns.helper(); }\n",
				}
				c := managed(t, w)
				gotImports := anyStatus(t, c, "SELECT module, COALESCE(local_name, ''), resolution FROM imports WHERE path='consumer"+g.ext+"' ORDER BY local_name")
				if want := "mod|React|resolved\nmod|ns|resolved\n"; gotImports != want {
					t.Errorf("imports = %q, want %q", gotImports, want)
				}
				gotCalls := anyStatus(t, c, "SELECT callee FROM calls WHERE path='consumer"+g.ext+"' ORDER BY callee")
				if want := "mod.greet\nmod.helper\n"; gotCalls != want {
					t.Errorf("calls = %q, want %q", gotCalls, want)
				}
			})

			t.Run("same_local_name_twice", func(t *testing.T) {
				w := workspace{
					"a" + g.ext:        "export default function fa() { return 1; }\n",
					"b" + g.ext:        "export default function fb() { return 2; }\n",
					"consumer" + g.ext: "import X from './a';\nimport X from './b';\nexport function run() { return X(); }\n",
				}
				c := managed(t, w)
				if gotGap := anyStatus(t, c, "SELECT count(*) FROM diagnostics WHERE path='consumer"+g.ext+"' AND relation='imports' AND reason='duplicate_binding'"); gotGap != "1\n" {
					t.Errorf("duplicate_binding gap = %q, want 1", gotGap)
				}
				if gotCalls := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='consumer"+g.ext+"'"); gotCalls != "0\n" {
					t.Errorf("duplicate binding resolved calls = %q, want 0", gotCalls)
				}
			})

			if g.typeOnly {
				t.Run("import_type_default", func(t *testing.T) {
					w := workspace{
						"mod" + g.ext:      "export default function greet() { return 1; }\n",
						"consumer" + g.ext: "import type X from './mod';\nexport function run() { return 1; }\n",
					}
					c := managed(t, w)
					if gotImports := anyStatus(t, c, "SELECT count(*) FROM imports WHERE path='consumer"+g.ext+"'"); gotImports != "0\n" {
						t.Errorf("import type emitted imports = %q, want 0", gotImports)
					}
				})
			}
		})
	}
}

func TestWebDefaultExportSyntaxAcrossGrammars(t *testing.T) {
	cases := []struct {
		name      string
		decl      string
		isDefault bool
	}{
		{name: "two_spaces", decl: "export  default function greet() { return 1; }\n", isDefault: true},
		{name: "newline", decl: "export default\nfunction greet() { return 1; }\n", isDefault: true},
		{name: "comment_after_default", decl: "export default/* comment */ function greet() { return 1; }\n", isDefault: true},
		{name: "comment_between_keywords", decl: "export /* comment */ default function greet() { return 1; }\n", isDefault: true},
		{name: "comment_word_default_on_named", decl: "export /* default */ function greet() { return 1; }\n", isDefault: false},
	}

	for _, ext := range []string{".js", ".jsx", ".ts"} {
		t.Run(strings.TrimPrefix(ext, "."), func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					w := workspace{
						"mod" + ext:   tc.decl,
						"def" + ext:   "import React from './mod';\nexport function run() { return React(); }\n",
						"named" + ext: "import { greet } from './mod';\nexport function run() { return greet(); }\n",
					}
					c := managed(t, w)
					wantDef, wantNamed := "def.run|mod.greet\n", ""
					if !tc.isDefault {
						wantDef, wantNamed = "", "named.run|mod.greet\n"
					}
					if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='def"+ext+"'"); got != wantDef {
						t.Errorf("default import calls = %q, want %q", got, wantDef)
					}
					if got := anyStatus(t, c, "SELECT caller, callee FROM calls WHERE path='named"+ext+"'"); got != wantNamed {
						t.Errorf("named import calls = %q, want %q", got, wantNamed)
					}
				})
			}
		})
	}
}
