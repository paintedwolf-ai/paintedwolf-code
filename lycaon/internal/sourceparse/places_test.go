package sourceparse

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

// placeLanguage is a project in which one followed call runs the function
// zork. Each form takes the place of that call. A site marks the place with
// @call and what the function is called there with @f.
type placeLanguage struct {
	name  string
	sites []placeSite
	forms []placeForm
	// alone are projects in which the function is reached without a followed
	// call and the form needs files of its own.
	alone []placeProject
	// harmless are lines that say the name and cannot run the function.
	harmless []string
}

type placeSite struct {
	name  string
	files workspace
	f     string
}

type placeForm struct {
	name, text string
	reason     graph.OpenReason
	// only is the site a form is valid at, or empty for all.
	only string
}

type placeProject struct {
	name   string
	files  workspace
	target string
	reason graph.OpenReason
}

var placeLanguages = []placeLanguage{
	{
		name: "python",
		sites: []placeSite{
			{"same file", workspace{"tools.py": "def zork():\n    return 1\n\ndef user(obj, run):\n    @call\n"}, "zork"},
			{"imported", workspace{"tools.py": "def zork():\n    return 1\n", "use.py": "from tools import zork\n\ndef user(obj, run):\n    @call\n"}, "zork"},
			{"renamed", workspace{"tools.py": "def zork():\n    return 1\n", "use.py": "from tools import zork as other\n\ndef user(obj, run):\n    @call\n"}, "other"},
			{"module", workspace{"tools.py": "def zork():\n    return 1\n", "use.py": "import tools\n\ndef user(obj, run):\n    @call\n"}, "tools.zork"},
		},
		forms: []placeForm{
			{"variable", "g = @f; g()", graph.OpenValue, ""},
			{"argument", "run(@f)", graph.OpenValue, ""},
			{"attribute", "obj.append = @f; obj.append()", graph.OpenValue, ""},
			{"list", "[@f][0]()", graph.OpenValue, ""},
			{"default", "(lambda g=@f: g())()", graph.OpenValue, ""},
			{"conditional", "(@f if obj else run)()", graph.OpenValue, ""},
			{"name of a comprehension", "run([zork for zork in obj]); run(@f)", graph.OpenValue, ""},
			{"list of its name", "run([zork for zork in @f])", graph.OpenValue, ""},
			{"name of a lambda", "run(lambda zork: zork); run(@f)", graph.OpenValue, ""},
			{"default of its name", "run(lambda zork=@f: zork())", graph.OpenValue, ""},
			{"decorator", "@@f\n    def inner(): pass", graph.OpenValue, ""},
			{"string", "getattr(obj, 'zork')()", graph.OpenText, ""},
			{"dotted string", "run('tools.zork')", graph.OpenText, ""},
			{"format string", "run(f'{@f()}')", "", ""},
			{"globals", "globals()['zo' + 'rk']()", graph.OpenContainer, "same file"},
			{"eval", "eval('zo' + 'rk()')", graph.OpenContainer, "same file"},
			{"module value", "run(tools)", graph.OpenContainer, "module"},
			{"module members", "vars(tools)['zo' + 'rk']()", graph.OpenContainer, "module"},
			{"module copied", "m = tools; getattr(m, 'zo' + 'rk')()", graph.OpenContainer, "module"},
			{"module by name", "__import__('tools')", graph.OpenContainer, ""},
			{"member of a value", "m = run(); m.x.zork(); run(tools)", graph.OpenContainer, "module"},
		},
		alone: []placeProject{
			{"wildcard", workspace{"tools.py": "def zork():\n    return 1\n", "use.py": "from tools import *\n\ndef user():\n    zork()\n"}, "zork", graph.OpenCall},
			{"grouped rebinding", workspace{"tools.py": "def zork():\n    return 1\nif X:\n    zork = Y\n\ndef user():\n    zork()\n"}, "zork", graph.OpenCall},
			{"decorated", workspace{"tools.py": "@register\ndef zork():\n    return 1\n"}, "zork", graph.OpenAttribute},
			{"operator", workspace{"tools.py": "class A:\n    def __len__(self):\n        return 1\n\ndef user(a):\n    len(a)\n"}, "__len__", graph.OpenLanguage},
			{"method", workspace{"tools.py": "class A:\n    def zork(self):\n        return 1\n\ndef user(a):\n    a.zork()\n"}, "zork", graph.OpenCall},
			{"method value", workspace{"tools.py": "class A:\n    def zork(self):\n        return 1\n\ndef user(a):\n    g = a.zork\n    g()\n"}, "zork", graph.OpenMember},
			{"computed member", workspace{"tools.py": "class A:\n    def zork(self):\n        return 1\n\ndef user(a, k):\n    getattr(a, k)()\n"}, "zork", graph.OpenComputed},
			{"package", workspace{"pkg/__init__.py": "", "pkg/tools.py": "def zork():\n    return 1\n", "use.py": "import pkg\n\ndef user(run):\n    run(pkg)\n"}, "zork", graph.OpenContainer},
			{"member of a package", workspace{"pkg/__init__.py": "", "pkg/tools.py": "def zork():\n    return 1\n", "use.py": "import pkg.tools\n\ndef user(run):\n    run(pkg.tools)\n"}, "zork", graph.OpenContainer},
			{"name of another module", workspace{"tools.py": "def zork():\n    return 1\n", "more.py": "from tools import zork\n", "use.py": "import more\n\ndef user():\n    more.zork()\n"}, "zork", ""},
			{"submodule", workspace{"pkg/__init__.py": "", "pkg/tools.py": "def zork():\n    return 1\n", "use.py": "from pkg import tools\n\ndef user(run):\n    run(tools)\n"}, "zork", graph.OpenContainer},
			{"syntax error", workspace{"tools.py": "def zork():\n    return 1\n\nx = = zork(\n"}, "zork", graph.OpenLost},
			{"passed on by a package", workspace{"pkg/__init__.py": "from .tools import zork\n", "pkg/tools.py": "def zork():\n    return 1\n", "use.py": "from pkg import zork\n\ndef user():\n    zork()\n"}, "zork", graph.OpenCall},
			{"renamed by a package", workspace{"pkg/__init__.py": "from .tools import zork as other\n", "pkg/tools.py": "def zork():\n    return 1\n", "use.py": "from pkg import other\n\ndef user():\n    other()\n"}, "zork", graph.OpenCall},
		},
		harmless: []string{"pass  # zork", "obj.zork = 1", "run(zork=1)", "obj.zork()", "run(lambda zork: zork)", "run([zork for zork in obj])"},
	},
	{
		name: "javascript",
		sites: []placeSite{
			{"same file", workspace{"tools.js": "export function zork() { return 1 }\nfunction user(obj, run) {\n  @call\n}\n"}, "zork"},
			{"imported", workspace{"tools.js": "export function zork() { return 1 }\n", "use.js": "import { zork } from './tools.js'\nfunction user(obj, run) {\n  @call\n}\n"}, "zork"},
			{"renamed", workspace{"tools.js": "export function zork() { return 1 }\n", "use.js": "import { zork as other } from './tools.js'\nfunction user(obj, run) {\n  @call\n}\n"}, "other"},
			{"module", workspace{"tools.js": "export function zork() { return 1 }\n", "use.js": "import * as t from './tools.js'\nfunction user(obj, run) {\n  @call\n}\n"}, "t.zork"},
		},
		forms:    webForms,
		alone:    append(webProjects("js"), placeProject{"required", workspace{"tools.js": "function zork() { return 1 }\nmodule.exports.other = zork\n", "use.js": "const t = require('./tools')\nfunction user() { t.other() }\n"}, "zork", graph.OpenValue}, placeProject{"exported object", workspace{"tools.js": "module.exports = { zork() { return 1 } }\n", "use.js": "const t = require('./tools')\nfunction user() { t.zork() }\n"}, "zork", graph.OpenCall}, placeProject{"script", workspace{"tools.js": "function zork() { return 1 }\n", "use.js": "function user() { zork() }\n"}, "zork", graph.OpenCall}),
		harmless: webHarmless,
	},
	{
		name: "typescript",
		sites: []placeSite{
			{"same file", workspace{"tools.ts": "export function zork(): number { return 1 }\nfunction user(obj: any, run: any) {\n  @call\n}\n"}, "zork"},
			{"imported", workspace{"tools.ts": "export function zork(): number { return 1 }\n", "use.ts": "import { zork } from './tools'\nfunction user(obj: any, run: any) {\n  @call\n}\n"}, "zork"},
			{"renamed", workspace{"tools.ts": "export function zork(): number { return 1 }\n", "use.ts": "import { zork as other } from './tools'\nfunction user(obj: any, run: any) {\n  @call\n}\n"}, "other"},
			{"module", workspace{"tools.ts": "export function zork(): number { return 1 }\n", "use.ts": "import * as t from './tools'\nfunction user(obj: any, run: any) {\n  @call\n}\n"}, "t.zork"},
		},
		forms:    append(slices.Clone(webForms), placeForm{"cast", "(@f as any)()", graph.OpenValue, ""}, placeForm{"asserted", "run(@f!)", graph.OpenValue, ""}),
		alone:    append(webProjects("ts"), placeProject{"decorated method", workspace{"tools.ts": "class A {\n  @register\n  zork() { return 1 }\n}\n"}, "zork", graph.OpenAttribute}),
		harmless: append(slices.Clone(webHarmless), "type T = { zork: number }"),
	},
	{
		name: "go",
		sites: []placeSite{
			{"same file", workspace{"lib/tools.go": "package lib\n\nfunc Zork() int { return 1 }\n\nfunc user(obj *T, run func(any)) {\n\t@call\n}\n"}, "Zork"},
			{"same package", workspace{"lib/tools.go": "package lib\n\nfunc Zork() int { return 1 }\n", "lib/use.go": "package lib\n\nfunc user(obj *T, run func(any)) {\n\t@call\n}\n"}, "Zork"},
		},
		forms: []placeForm{
			{"variable", "g := @f; g()", graph.OpenValue, ""},
			{"argument", "run(@f)", graph.OpenValue, ""},
			{"field", "obj.append = @f; obj.append()", graph.OpenValue, ""},
			{"literal", "_ = T{append: @f}", graph.OpenValue, ""},
			{"slice", "[]func() int{@f}[0]()", graph.OpenValue, ""},
			{"map", "_ = map[string]func() int{\"x\": @f}", graph.OpenValue, ""},
			{"shadowed later", "if x := 1; x > 0 { Zork := run; _ = Zork }; run(@f)", graph.OpenValue, ""},
			{"own initializer", "Zork := @f; Zork()", graph.OpenValue, ""},
			{"string", "run(\"Zork\")", graph.OpenText, ""},
			{"name of a block", "{ Zork := 1; run(Zork) }; run(@f)", graph.OpenValue, ""},
			{"name of a parameter", "run(func(Zork int) { run(Zork) }); run(@f)", graph.OpenValue, ""},
			{"name of a loop", "for Zork := range 3 { run(Zork) }; run(@f)", graph.OpenValue, ""},
			{"converted", "http.HandlerFunc(@f).Serve()", graph.OpenValue, ""},
		},
		alone: []placeProject{
			{"other package", workspace{"lib/tools.go": "package lib\n\nfunc Zork() int { return 1 }\n", "use/use.go": "package use\n\nimport \"example.org/m/lib\"\n\nfunc user() { lib.Zork() }\n"}, "Zork", graph.OpenCall},
			{"value of other package", workspace{"lib/tools.go": "package lib\n\nfunc Zork() int { return 1 }\n", "use/use.go": "package use\n\nimport t \"example.org/m/lib\"\n\nfunc user() { g := t.Zork; g() }\n"}, "Zork", graph.OpenValue},
			{"dot import", workspace{"lib/tools.go": "package lib\n\nfunc Zork() int { return 1 }\n", "use/use.go": "package use\n\nimport . \"example.org/m/lib\"\n\nfunc user() { Zork() }\n"}, "Zork", graph.OpenCall},
			{"method", workspace{"lib/tools.go": "package lib\n\ntype T struct{}\n\nfunc (t T) Zork() int { return 1 }\n\nfunc user(t T) { t.Zork() }\n"}, "Zork", graph.OpenCall},
			{"method value", workspace{"lib/tools.go": "package lib\n\ntype T struct{}\n\nfunc (t T) Zork() int { return 1 }\n\nfunc user(t T) { g := t.Zork; g() }\n"}, "Zork", graph.OpenMember},
			{"method by name", workspace{"lib/tools.go": "package lib\n\nimport \"reflect\"\n\ntype T struct{}\n\nfunc (t T) Zork() int { return 1 }\n\nfunc user(t T, k string) { reflect.ValueOf(t).MethodByName(k).Call(nil) }\n"}, "Zork", graph.OpenComputed},
			{"initializer", workspace{"lib/tools.go": "package lib\n\nfunc init() {}\n"}, "init", graph.OpenLanguage},
			{"link name", workspace{"lib/tools.go": "package lib\n\nfunc Zork() int { return 1 }\n", "use/use.go": "package use\n\n//go:linkname other example.org/m/lib.Zork\nfunc other() int\n"}, "Zork", graph.OpenText},
			{"syntax error", workspace{"lib/tools.go": "package lib\n\nfunc Zork() int { return 1 }\n\nfunc = Zork {\n"}, "Zork", graph.OpenLost},
		},
		harmless: []string{"run(1) // Zork", "obj.Zork = 1", "obj.Zork()", "_ = T{Zork: 1}", "run(func(Zork int) { run(Zork) })", "{ Zork := 1; run(Zork) }"},
	},
	{
		name: "rust",
		sites: []placeSite{
			{"same file", workspace{"src/lib.rs": "fn zork() -> i32 { 1 }\nfn user(obj: T, run: fn(i32)) {\n    @call;\n}\n"}, "zork"},
			{"imported", workspace{"src/lib.rs": "mod tools;\nmod usage;\n", "src/tools.rs": "pub fn zork() -> i32 { 1 }\n", "src/usage.rs": "use crate::tools::zork;\nfn user(obj: T, run: fn(i32)) {\n    @call;\n}\n"}, "zork"},
			{"renamed", workspace{"src/lib.rs": "mod tools;\nmod usage;\n", "src/tools.rs": "pub fn zork() -> i32 { 1 }\n", "src/usage.rs": "use crate::tools::zork as other;\nfn user(obj: T, run: fn(i32)) {\n    @call;\n}\n"}, "other"},
			{"module", workspace{"src/lib.rs": "mod tools;\nmod usage;\n", "src/tools.rs": "pub fn zork() -> i32 { 1 }\n", "src/usage.rs": "use crate::tools;\nfn user(obj: T, run: fn(i32)) {\n    @call;\n}\n"}, "tools::zork"},
		},
		forms: []placeForm{
			{"variable", "let g = @f; g()", "", ""},
			{"argument", "run(@f)", "", ""},
			{"field", "obj.append = @f", "", ""},
			{"literal", "let t = T { append: @f }", "", ""},
			{"own initializer", "let zork = @f; zork()", "", ""},
			{"macro argument", "assert!(@f() == 1)", graph.OpenMacro, ""},
			{"nested macro", "println!(\"{}\", vec![@f()].len())", graph.OpenMacro, ""},
			{"string", "run(\"zork\")", graph.OpenText, ""},
			{"name of a block", "{ let zork = 1; run(zork) }; run(@f)", "", ""},
			{"name of a parameter", "run(|zork| zork); run(@f)", "", ""},
			{"name of a pattern", "if let Some(zork) = obj { run(zork) }; run(@f)", "", ""},
			{"path", "crate::tools::zork(1).then(@f)", "", ""},
		},
		alone: []placeProject{
			{"wildcard", workspace{"src/lib.rs": "mod tools;\nmod usage;\n", "src/tools.rs": "pub fn zork() -> i32 { 1 }\n", "src/usage.rs": "use crate::tools::*;\nfn user() { zork(); }\n"}, "zork", graph.OpenCall},
			{"list", workspace{"src/lib.rs": "mod tools;\nmod usage;\n", "src/tools.rs": "pub fn zork() -> i32 { 1 }\n", "src/usage.rs": "use crate::tools::{zork};\nfn user() { zork(); }\n"}, "zork", graph.OpenImport},
			{"list renamed", workspace{"src/lib.rs": "mod tools;\nmod usage;\n", "src/tools.rs": "pub fn zork() -> i32 { 1 }\n", "src/usage.rs": "use crate::tools::{zork as other};\nfn user() { other(); }\n"}, "zork", graph.OpenImport},
			{"passed on", workspace{"src/lib.rs": "mod tools;\nmod usage;\npub use crate::tools::zork as other;\n", "src/tools.rs": "pub fn zork() -> i32 { 1 }\n", "src/usage.rs": "use crate::other;\nfn user() { other(); }\n"}, "zork", ""},
			{"attribute", workspace{"src/lib.rs": "#[test]\nfn zork() {}\n"}, "zork", graph.OpenAttribute},
			{"trait", workspace{"src/lib.rs": "struct A;\nimpl Drop for A { fn drop(&mut self) {} }\n"}, "drop", graph.OpenLanguage},
			{"method", workspace{"src/lib.rs": "struct A;\nimpl A { fn zork(&self) {} }\nfn user(a: A) { a.zork(); }\n"}, "zork", graph.OpenCall},
			{"macro body", workspace{"src/lib.rs": "fn zork() {}\nmacro_rules! m { () => { zork() } }\nfn user() { m!(); }\n"}, "zork", graph.OpenMacro},
			{"raw name", workspace{"src/lib.rs": "fn zork() {}\nfn user(run: fn(i32)) { run(r#zork); }\n"}, "zork", graph.OpenValue},
		},
		harmless: []string{"run(1) /* zork */", "obj.zork = 1", "obj.zork()", "let t = T { zork: 1 }"},
	},
	{
		name: "c",
		sites: []placeSite{
			{"same file", workspace{"tools.c": "int zork(void) { return 1; }\nint user(struct T *obj, int (*run)(void *)) {\n  @call;\n  return 0;\n}\n"}, "zork"},
		},
		forms: []placeForm{
			{"variable", "int (*g)(void) = @f; g()", graph.OpenValue, ""},
			{"address", "run(&@f)", graph.OpenValue, ""},
			{"argument", "run(@f)", graph.OpenValue, ""},
			{"field", "obj->append = @f; obj->append()", graph.OpenValue, ""},
			{"table", "struct T t = { .append = @f }", graph.OpenValue, ""},
			{"positional table", "struct T t = { @f }", graph.OpenValue, ""},
			{"name of a block", "{ int zork = 1; run(zork); } run(@f)", graph.OpenValue, ""},
			{"string", "run(dlsym(0, \"zork\"))", graph.OpenText, ""},
			{"macro body", "\n#define CALL @f()\n  CALL", graph.OpenText, ""},
		},
		alone: []placeProject{
			{"other file", workspace{"tools.c": "int zork(void) { return 1; }\n", "use.c": "int zork(void);\nint user(void) { return zork(); }\n"}, "zork", graph.OpenCall},
			{"included file", workspace{"tools.c": "static int zork(void) { return 1; }\n", "use.c": "#include \"tools.c\"\nint user(void) { return zork(); }\n"}, "zork", graph.OpenCall},
			{"attribute", workspace{"tools.c": "__attribute__((constructor)) static int zork(void) { return 1; }\n"}, "zork", graph.OpenAttribute},
			{"another language", workspace{"tools.c": "int zork(void) { return 1; }\n", "use.py": "import ctypes\n\ndef user(lib):\n    lib.zork()\n"}, "zork", graph.OpenCall},
			{"start", workspace{"tools.c": "int main(void) { return 1; }\n"}, "main", graph.OpenLanguage},
		},
		harmless: []string{"run(0) /* zork */", "obj->zork = 1", "obj->zork()", "goto zork; zork: run(0)"},
	},
	{
		name: "cairo",
		sites: []placeSite{
			{"same file", workspace{"src/lib.cairo": "fn zork() -> u8 { 1 }\nfn user(obj: T) {\n    @call;\n}\n"}, "zork"},
		},
		forms: []placeForm{
			{"variable", "let g = @f; g()", "", ""},
			{"argument", "run(@f)", "", ""},
			{"macro argument", "assert!(@f() == 1)", "", ""},
			{"string", "run(\"zork\")", graph.OpenText, ""},
			{"selector", "run(selector!(\"zork\"))", "", ""},
		},
		alone: []placeProject{
			{"wildcard", workspace{"src/lib.cairo": "mod tools;\nmod usage;\n", "src/tools.cairo": "pub fn zork() -> u8 { 1 }\n", "src/usage.cairo": "use crate::tools::*;\nfn user() { zork(); }\n"}, "zork", graph.OpenCall},
			{"entry point", workspace{"src/lib.cairo": "#[external(v0)]\nfn zork() -> u8 { 1 }\n"}, "zork", graph.OpenAttribute},
			{"unread file", workspace{"src/lib.cairo": "fn zork() -> u8 { 1 }\n", "src/big.cairo": strings.Repeat(" ", graph.MaxFileBytes+1)}, "zork", graph.OpenUnread},
		},
		harmless: []string{"run(1) // zork"},
	},
}

var webForms = []placeForm{
	{"variable", "const g = @f; g()", graph.OpenValue, ""},
	{"argument", "run(@f)", graph.OpenValue, ""},
	{"attribute", "obj.append = @f; obj.append()", graph.OpenValue, ""},
	{"property", "run({ append: @f })", graph.OpenValue, ""},
	{"shorthand", "run({ zork })", graph.OpenValue, "same file"},
	{"spread", "run([...[@f]])", graph.OpenValue, ""},
	{"default", "((g = @f) => g())()", graph.OpenValue, ""},
	{"bound", "@f.call(null)", "", ""},
	{"own initializer", "{ const zork = @f; zork() }", graph.OpenValue, "renamed"},
	{"name of a block", "if (obj) { const zork = 1; run(zork) }; run(@f)", graph.OpenValue, ""},
	{"function of a block", "if (obj) { function zork() {}; zork() }; run(@f)", graph.OpenValue, ""},
	{"name of a parameter", "obj((zork) => zork); run(@f)", graph.OpenValue, ""},
	{"name of a loop", "for (const zork of obj) { run(zork) }; run(@f)", graph.OpenValue, ""},
	{"caught name", "try { obj() } catch (zork) { run(zork) }; run(@f)", graph.OpenValue, ""},
	{"default of its name", "obj((zork = @f) => zork())", graph.OpenValue, "renamed"},
	{"assigned over", "if (obj) { obj = @f }; obj()", graph.OpenValue, ""},
	{"string", "obj['zork']()", graph.OpenText, ""},
	{"template", "run(`${@f}`)", graph.OpenValue, ""},
	{"module value", "run(t)", graph.OpenContainer, "module"},
	{"module spread", "run({ ...t })", graph.OpenContainer, "module"},
	{"module member by key", "t['zo' + 'rk']()", graph.OpenContainer, "module"},
	{"module copied", "const m = t; m.zork()", graph.OpenContainer, "module"},
	{"module loaded", "import('./tools').then(m => m['zo' + 'rk']())", graph.OpenContainer, ""},
	{"eval", "eval('zo' + 'rk()')", graph.OpenContainer, "same file"},
}

var webHarmless = []string{"run(1) // zork", "obj.zork = 1", "obj.zork()", "run({ zork: 1 })", "run((zork) => zork())", "{ const zork = 1; run(zork) }"}

func webProjects(ext string) []placeProject {
	file := func(name string) string { return name + "." + ext }
	return []placeProject{
		{"default export", workspace{file("tools"): "function zork() { return 1 }\nexport default zork\n", file("use"): "import other from './tools'\nfunction user() { other() }\n"}, "zork", graph.OpenValue},
		{"declared default", workspace{file("tools"): "export default function zork() { return 1 }\n", file("use"): "import other from './tools'\nfunction user() { other() }\n"}, "zork", graph.OpenValue},
		{"exported under another name", workspace{file("tools"): "function zork() { return 1 }\nexport { zork as other }\n", file("use"): "import { other } from './tools'\nfunction user() { other() }\n"}, "zork", graph.OpenCall},
		{"passed on under another name", workspace{file("tools"): "export function zork() { return 1 }\n", file("index"): "export { zork as other } from './tools'\n", file("use"): "import { other } from './index'\nfunction user(run) { run(other) }\n"}, "zork", graph.OpenValue},
		{"passed on as a module", workspace{file("tools"): "export function zork() { return 1 }\n", file("index"): "export * as t from './tools'\n", file("use"): "import { t } from './index'\nfunction user(run) { run(t) }\n"}, "zork", graph.OpenContainer},
		{"unknown module", workspace{file("tools"): "export function zork() { return 1 }\n", file("use"): "import { zork } from '@app/tools'\nfunction user() { zork() }\n"}, "zork", graph.OpenCall},
		{"method", workspace{file("tools"): "class A { zork() { return 1 } }\nfunction user(a) { a.zork() }\n"}, "zork", graph.OpenCall},
		{"method value", workspace{file("tools"): "class A { zork() { return 1 } }\nfunction user(a) { const g = a.zork; g() }\n"}, "zork", graph.OpenMember},
		{"computed member", workspace{file("tools"): "class A { zork() { return 1 } }\nfunction user(a, k) { a[k]() }\n"}, "zork", graph.OpenComputed},
		{"read as a property", workspace{file("tools"): "class A { get zork() { return 1 } }\nfunction user(a) { return a.zork }\n"}, "zork", graph.OpenLanguage},
		{"syntax error", workspace{file("tools"): "export function zork() { return 1 }\nlet = = zork(;\n"}, "zork", ""},
	}
}

// askPlaces asks for the places of the function with a name. Only its own file
// is called tools or lib.
func askPlaces(t *testing.T, files workspace, name string) graph.Places {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	source := graph.NewSourceWithBudget(cache, files, New(), nil)
	defer func() { testutil.FailErr(t, "close source", source.Close()) }()
	snap, err := source.Load(t.Context(), []string{"definitions"})
	testutil.FailErr(t, "load definitions", err)
	cols := schemaCols(t, "definitions")
	var ids []string
	for _, row := range snap.Tables["definitions"] {
		if reqString(t, row, cols, "name") == name && reqString(t, row, cols, "kind") == "function" && !strings.Contains(reqString(t, row, cols, "path"), "use") {
			ids = append(ids, reqString(t, row, cols, "id"))
		}
	}
	if len(ids) != 1 {
		t.Fatalf("%d definitions of %s in %q", len(ids), name, files)
	}
	places, err := source.LoadPlaces(t.Context(), ids[0])
	testutil.FailErr(t, "load places", err)
	return places
}

// at puts a line at the marked place of a site.
func (s placeSite) at(line string) workspace {
	files := maps.Clone(s.files)
	for path, text := range files {
		files[path] = strings.ReplaceAll(text, "@call", strings.ReplaceAll(line, "@f", s.f))
	}
	return files
}

func (l placeLanguage) target() string {
	if l.name == "go" {
		return "Zork"
	}
	return "zork"
}

// projects are every form at every site, and the projects of their own.
func (l placeLanguage) projects() (out []placeProject) {
	for _, site := range l.sites {
		for _, form := range l.forms {
			if form.only == "" || form.only == site.name {
				out = append(out, placeProject{site.name + ", " + form.name, site.at(form.text), l.target(), form.reason})
			}
		}
	}
	for _, p := range l.alone {
		p.name = "alone, " + p.name
		out = append(out, p)
	}
	return out
}

func describe(files workspace, places []graph.Place) string {
	var out strings.Builder
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if len(files[path]) < 4096 {
			fmt.Fprintf(&out, "-- %s\n%s", path, files[path])
		}
	}
	for _, p := range places {
		fmt.Fprintf(&out, "open %s:%d:%d %s\n", p.Path, p.Line, p.Column, p.Reason)
	}
	return out.String()
}

// A call that is followed is the only caller and leaves nothing open.
func TestFollowedCallIsTheWholeAnswer(t *testing.T) {
	t.Parallel()
	for _, lang := range placeLanguages {
		for _, site := range lang.sites {
			t.Run(lang.name+", "+site.name, func(t *testing.T) {
				t.Parallel()
				files := site.at("@f()")
				got := askPlaces(t, files, lang.target())
				if len(got.Callers) != 1 || len(got.Open) != 0 {
					t.Errorf("%d callers\n%s", len(got.Callers), describe(files, got.Open))
				}
			})
		}
	}
}

// Whatever form takes the place of a followed call, the answer never says that
// nothing calls the function.
func TestFunctionHandedOnIsNeverWithoutCallers(t *testing.T) {
	t.Parallel()
	for _, lang := range placeLanguages {
		for _, p := range lang.projects() {
			t.Run(lang.name+", "+p.name, func(t *testing.T) {
				t.Parallel()
				got := askPlaces(t, p.files, p.target)
				if len(got.Open)+len(got.Callers) == 0 {
					t.Fatalf("the answer is that nothing calls it\n%s", describe(p.files, nil))
				}
				if p.reason != "" && !slices.ContainsFunc(got.Open, func(o graph.Place) bool { return o.Reason == p.reason }) {
					t.Errorf("no place is open for %s\n%s", p.reason, describe(p.files, got.Open))
				}
				for _, o := range got.Open {
					if o.Path == "" || o.Line == 0 && o.Reason != graph.OpenUnread {
						t.Errorf("an open place has no position: %+v", o)
					}
				}
			})
		}
	}
}

// Leaving out any one reason makes some project look as if nothing called the
// function, so the projects notice every reason that is lost.
func TestProjectsNoticeEveryReasonLeftOut(t *testing.T) {
	t.Parallel()
	missing := map[graph.OpenReason]bool{}
	for _, reason := range graph.OpenReasons {
		missing[reason] = true
	}
	for _, lang := range placeLanguages {
		for _, p := range lang.projects() {
			reasons := map[graph.OpenReason]bool{}
			for _, o := range askPlaces(t, p.files, p.target).Open {
				reasons[o.Reason] = true
			}
			if len(reasons) == 1 {
				for reason := range reasons {
					delete(missing, reason)
				}
			}
		}
	}
	if len(missing) > 0 {
		t.Errorf("no project depends on %v alone", slices.Sorted(maps.Keys(missing)))
	}
}

// A place that says the name and cannot run the function is not open.
func TestHarmlessPlacesAreNotOpen(t *testing.T) {
	t.Parallel()
	for _, lang := range placeLanguages {
		for _, line := range lang.harmless {
			t.Run(lang.name+", "+line, func(t *testing.T) {
				t.Parallel()
				files := lang.sites[0].at(line)
				if got := askPlaces(t, files, lang.target()); len(got.Open) != 0 || len(got.Callers) != 0 {
					t.Errorf("%d callers\n%s", len(got.Callers), describe(files, got.Open))
				}
			})
		}
	}
}
