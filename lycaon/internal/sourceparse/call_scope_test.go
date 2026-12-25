package sourceparse

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A call in front of a body, such as in a default, runs where the language says
// and never means a name of that body unless the language lets it. A bare name
// reaches a member only in languages where members are in scope. want is the
// callee of each call, or the reason that it is left open.
func TestCallsMeanWhatTheirPlaceCanSee(t *testing.T) {
	for _, tc := range []callPlace{
		{"python default", "a.py", "def seed():\n    return 1\ndef build(x=seed()):\n    def seed():\n        return 2\n    return x\n", "a.seed"},
		{"python typed default", "a.py", "def seed():\n    return 1\ndef build(x: int = seed()):\n    def seed():\n        return 2\n    return x\n", "a.seed"},
		{"python annotation", "a.py", "def seed():\n    return 1\ndef build(x: seed()) -> seed():\n    def seed():\n        return 2\n    return x\n", "a.seed a.seed"},
		{"python default other param", "a.py", "def seed():\n    return 1\ndef build(seed, x=seed()):\n    return x\n", "a.seed"},
		{"python base", "a.py", "def seed():\n    return 1\nclass Build(seed(), metaclass=seed()):\n    def seed(self):\n        return 2\n", "a.seed a.seed"},
		{"python nested default", "a.py", "def seed():\n    return 1\ndef outer():\n    def build(x=seed()):\n        def seed():\n            return 2\n        return x\n    return build\n", "a.seed"},
		{"python decorator", "a.py", "def seed():\n    return 1\n@seed()\ndef build(x):\n    def seed():\n        return 2\n    return x\n", "a.seed"},
		{"python body", "a.py", "def seed():\n    return 1\ndef build(x):\n    def seed():\n        return 2\n    return seed()\n", "a.build.seed"},
		{"python class body", "a.py", "class A:\n    def seed():\n        return 1\n    x = seed()\n", "a.A.seed"},
		{"python lambda in class", "a.py", "def seed():\n    return 0\nclass A:\n    def seed():\n        return 1\n    x = lambda: seed()\n", "a.seed"},
		{"js default", "a.js", "function seed() { return 1 }\nfunction build(x = seed()) {\n  function seed() { return 2 }\n  return x\n}\n", "a.seed"},
		{"js arrow", "a.js", "function seed() { return 1 }\nconst build = (x = seed()) => {\n  function seed() { return 2 }\n  return x\n}\n", "a.seed"},
		{"js destructured", "a.js", "function seed() { return 1 }\nfunction build({x = seed()}) {\n  function seed() { return 2 }\n  return x\n}\n", "a.seed"},
		{"js body var", "a.js", "function seed() { return 1 }\nfunction build(x = seed()) {\n  var seed = 2\n  return x\n}\n", "a.seed"},
		{"js own param", "a.js", "function seed() { return 1 }\nfunction build(seed, x = seed()) {\n  return x\n}\n", "shadowed_binding"},
		{"js extends", "a.js", "function seed() { return 1 }\nclass Build extends seed() {\n  seed() { return 2 }\n}\n", "a.seed"},
		{"js method", "a.js", "function seed() { return 1 }\nclass Build {\n  make(x = seed()) {\n    function seed() { return 2 }\n    return x\n  }\n}\n", "a.seed"},
		{"js bare member", "a.js", "function seed() { return 1 }\nclass A {\n  seed() { return 2 }\n  go() { return seed() }\n}\n", "a.seed"},
		{"js field", "a.js", "function seed() { return 1 }\nclass A {\n  seed() { return 2 }\n  x = seed()\n}\n", "a.seed"},
		{"ts default", "a.ts", "function seed() { return 1 }\nfunction build(x = seed()) {\n  function seed() { return 2 }\n  return x\n}\n", "a.seed"},
		{"ts extends", "a.ts", "function seed() { return 1 }\nclass Build extends seed() {\n  seed() { return 2 }\n}\n", "a.seed"},
		{"ts decorator", "a.ts", "function seed() { return 1 }\n@seed()\nclass Build {\n  seed() { return 2 }\n}\n", "a.seed"},
		{"ts bare member", "a.ts", "function seed() { return 1 }\nclass A {\n  seed() { return 2 }\n  go() { return seed() }\n}\n", "a.seed"},
		{"kotlin default", "a.kt", "fun seed(): Int = 1\nfun build(x: Int = seed()): Int {\n    fun seed(): Int = 2\n    return x\n}\n", "a.seed"},
		{"kotlin base", "a.kt", "fun seed(): Int = 1\nclass Build : Base(seed()) {\n    fun seed(): Int = 2\n}\n", "ambiguous_target"},
		{"kotlin ctor default", "a.kt", "fun seed(): Int = 1\nclass Build(val x: Int = seed()) {\n    fun seed(): Int = 2\n}\n", "ambiguous_target"},
		{"kotlin member", "a.kt", "fun seed(): Int = 1\nclass A {\n    fun seed(): Int = 2\n    fun go(): Int = seed()\n}\n", "a.A.seed"},
		{"scala default", "a.scala", "object M {\n  def seed(): Int = 1\n  def build(x: Int = seed()): Int = {\n    def seed(): Int = 2\n    x\n  }\n}\n", "a.M.seed"},
		{"scala base", "a.scala", "object M {\n  def seed(): Int = 1\n  class Build extends Base(seed()) {\n    def seed(): Int = 2\n  }\n}\n", "ambiguous_target"},
		{"scala ctor", "a.scala", "object M {\n  def seed(): Int = 1\n  class Build(x: Int = seed()) {\n    def seed(): Int = 2\n  }\n}\n", "ambiguous_target"},
		{"swift default", "a.swift", "func seed() -> Int { return 1 }\nfunc build(x: Int = seed()) -> Int {\n    func seed() -> Int { return 2 }\n    return x\n}\n", "a.seed"},
		{"julia default", "a.jl", "function seed()\n  1\nend\nfunction build(x = seed())\n  function seed()\n    2\n  end\n  x\nend\n", "a.seed"},
		{"julia plain body", "a.jl", "seed() = 1\nfunction build(x)\n  seed() = 2\n  seed()\nend\n", "a.build.seed"},
		{"ruby default", "a.rb", "def seed()\n  1\nend\ndef build(x = seed())\n  def seed()\n    2\n  end\n  x\nend\n", "ambiguous_target"},
		{"ruby base", "a.rb", "def seed()\n  1\nend\nclass Build < seed()\n  def seed()\n    2\n  end\nend\n", "a.seed"},
		{"ruby member", "a.rb", "def seed()\n  1\nend\nclass A\n  def seed()\n    2\n  end\n  def go()\n    seed()\n  end\nend\n", "a.A.seed"},
		{"ocaml default", "a.ml", "let seed () = 1\nlet build ?(x = seed ()) () =\n  let seed () = 2 in\n  x\n", "a.seed"},
		{"commonlisp default", "a.lisp", "(defun seed () 1)\n(defun build (&optional (x (seed)))\n  (defun seed () 2)\n  x)\n", "ambiguous_target"},
		{"r default", "a.R", "seed <- function() 1\nbuild <- function(x = seed()) {\n  seed <- function() 2\n  x\n}\n", "ambiguous_target"},
		{"c_sharp base ctor", "a.cs", "class A : B {\n  static int Seed() { return 1; }\n  A(int x) : base(Seed()) {\n    int Seed() { return 2; }\n  }\n}\n", "ambiguous_target"},
		{"powershell default", "a.ps1", "function Seed { 1 }\nfunction Build($x = (Seed)) {\n  function Seed { 2 }\n  $x\n}\n", "a.Seed"},
		{"powershell param block", "a.ps1", "function Seed { 1 }\nfunction Build {\n  param($x = (Seed))\n  function Seed { 2 }\n  $x\n}\n", "a.Seed"},
		{"php default", "a.php", "<?php\nfunction seed() { return 1; }\nfunction build($x = seed()) {\n  function seed() { return 2; }\n  return $x;\n}\n", "ambiguous_target"},
		{"php bare member", "a.php", "<?php\nfunction seed() { return 1; }\nclass A {\n  function seed() { return 2; }\n  function go() { return seed(); }\n}\n", "a.seed"},
		{"hack default", "a.hack", "function seed(): int { return 1; }\nfunction build(int $x = seed()): int {\n  function seed(): int { return 2; }\n  return $x;\n}\n", "ambiguous_target"},
		{"hack bare member", "a.hack", "function seed(): int { return 1; }\nclass A {\n  public function seed(): int { return 2; }\n  public function go(): int { return seed(); }\n}\n", "a.seed"},
		{"rust bare assoc", "a.rs", "fn seed() -> i32 { 1 }\nstruct A;\nimpl A {\n    fn seed() -> i32 { 2 }\n    fn go() -> i32 { seed() }\n}\n", "a.seed"},
		{"groovy default", "a.groovy", "def seed() { return 1 }\ndef build(x = seed()) {\n  def seed() { return 2 }\n  return x\n}\n", "ambiguous_target"},
		{"perl signature", "a.pl", "sub seed { return 1 }\nsub build($x = seed()) {\n  sub seed { return 2 }\n  return $x;\n}\n", "ambiguous_target"},
		{"dart default", "a.dart", "int seed() { return 1; }\nint build({int x = seed()}) {\n  int seed() { return 2; }\n  return x;\n}\n", "shadowed_binding"},
		{"lua none", "a.lua", "function seed() return 1 end\nfunction build(x)\n  local function seed() return 2 end\n  return seed()\nend\n", "a.build.seed"},
	} {
		t.Run(tc.name, tc.check)
	}
}

type callPlace struct{ name, path, text, want string }

func (tc callPlace) check(t *testing.T) { tc.checkWith(t, nil) }

func (tc callPlace) checkWith(t *testing.T, others workspace) {
	base := workspace{tc.path: tc.text}
	maps.Copy(base, others)
	assertDocAndSummaryParity(t, tc.name, base)
	tc.means(t, base)
}

func (tc callPlace) means(t *testing.T, base workspace) {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
	src := graph.NewSourceWithBudget(cache, base, New(), nil)
	t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
	snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "load snapshot", err)
	var got []string
	for row, count := range callRowMultiset(t, snap) {
		got = append(got, slices.Repeat([]string{row.callee}, count)...)
	}
	for reason, count := range resolutionReasonsByPath(t, snap)[tc.path] {
		got = append(got, slices.Repeat([]string{reason}, count)...)
	}
	slices.Sort(got)
	want := strings.Fields(tc.want)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("calls mean %v, want %v", got, want)
	}
}

// Every form that holds declarations keeps their names to itself. A bare name
// inside means a member only where the language lets it, and never one outside.
func TestMembersKeepTheirPlace(t *testing.T) {
	const js, php, hack = "function seed() { return 1 }\n", "<?php\nfunction seed() { return 1; }\n", "function seed(): int { return 1; }\n"
	const rust, cairo, csharp = "fn seed() -> i32 { 1 }\n", "fn seed() -> u32 { 1 }\n", "{ static int Seed() { return 1; } static int Go() { return Seed(); } }\n"
	for _, tc := range []callPlace{
		{"js object", "a.js", js + "export const api = { seed(u) { return seed(u) }, go: () => seed() }\n", "a.seed a.seed"},
		{"js global", "a.js", "export const api = { fetch(url) { return fetch(url) } }\n", "unresolved_target"},
		{"js nested object", "a.js", js + "export const api = { inner: { seed() { return seed() } } }\n", "a.seed"},
		{"js class value", "a.js", js + "const A = class { seed() { return 2 }\n go() { return seed() } }\n", "a.seed"},
		{"js class value base", "a.js", js + "const A = class extends seed() { seed() { return 2 } }\n", "a.seed"},
		{"js static block", "a.js", js + "class A { static seed() { return 2 }\n static { seed() } }\n", "a.seed"},
		{"ts abstract", "a.ts", js + "abstract class A { seed() { return 2 }\n go() { return seed() } }\n", "a.seed"},
		{"ts object", "a.ts", js + "const api = { seed(u: number) { return seed() } }\n", "a.seed"},
		{"ts namespace", "a.ts", js + "namespace N { function seed() { return 2 }\n function go() { return seed() } }\nfunction out() { return seed() }\n", "a.N.seed a.seed"},
		{"vue options", "a.vue", "<script>\nexport default { methods: { save() { return 1 }, run() { save() } } }\n</script>\n", "unresolved_target"},
		{"php trait", "a.php", php + "trait T { function seed() { return 2; } function go() { return seed(); } }\n", "a.seed"},
		{"php interface", "a.php", php + "interface T { function seed(); }\nfunction go() { return seed(); }\n", "a.seed"},
		{"php enum", "a.php", php + "enum E { case A; function seed() { return 2; } function go() { return seed(); } }\n", "a.seed"},
		{"php anonymous", "a.php", php + "$x = new class { function seed() { return 2; } function go() { return seed(); } };\n", "a.seed constructor_call"},
		{"php namespaces", "a.php", "<?php\nnamespace A;\nfunction seed() { return 1; }\nnamespace B;\nfunction go() { return seed(); }\n", "unresolved_target"},
		{"hack trait", "a.hack", hack + "trait T { public function seed(): int { return 2; } public function go(): int { return seed(); } }\n", "a.seed"},
		{"hack interface", "a.hack", hack + "interface T { public function seed(): int; }\nfunction go(): int { return seed(); }\n", "a.seed"},
		{"rust trait", "a.rs", rust + "trait T { fn seed() -> i32 { 2 } fn go() -> i32 { seed() } }\n", "a.seed"},
		{"rust module", "a.rs", rust + "mod m { fn go() -> i32 { seed() } }\n", "unresolved_target"},
		{"rust module glob", "a.rs", rust + "mod m { use super::*; fn go() -> i32 { seed() } }\n", "a.seed"},
		{"cairo impl", "a.cairo", cairo + "impl I of T { fn seed() -> u32 { 2 } fn go() -> u32 { seed() } }\n", "a.seed"},
		{"cairo module", "a.cairo", cairo + "mod m { fn go() -> u32 { seed() } }\n", "unresolved_target"},
		{"lua receiver", "a.lua", "local M = {}\nfunction M.print(x) print(x) end\nfunction M:show(x) show(x) end\n", "unresolved_target unresolved_target"},
		{"go method", "a.go", "package a\ntype T struct{}\nfunc (t T) seed() int { return 1 }\nfunc run() int { return seed() }\n", "unresolved_target"},
		{"kotlin receiver", "a.kt", "fun String.seed(): Int = 1\nfun run(): Int = seed()\n", "unresolved_target"},
		{"kotlin companion", "a.kt", "class C { companion object { fun seed(): Int = 1 }\n fun run(): Int = seed() }\n", "a.C.seed"},
		{"kotlin base", "a.kt", "fun seed(): Int = 1\nopen class B { fun seed(): Int = 2 }\nclass A : B() { fun run(): Int = seed() }\n", "ambiguous_target"},
		{"cpp struct", "a.cpp", "int seed() { return 1; }\nstruct S { int seed() { return 2; } int run() { return seed(); } };\nint out() { return seed(); }\n", "a.S.seed a.seed"},
		{"cpp union", "a.cpp", "union S { int seed() { return 2; } int run() { return seed(); } };\nint out() { return seed(); }\n", "a.S.seed unresolved_target"},
		{"cpp method outside", "a.cpp", "int seed() { return 1; }\nstruct S { int seed() { return 2; } int run(); };\nint S::run() { return seed(); }\n", "ambiguous_target"},
		{"cpp unnamed namespace", "a.cpp", "namespace { int seed() { return 1; } }\nint out() { return seed(); }\n", "a.seed"},
		{"c_sharp struct", "a.cs", "struct A " + csharp + "struct B " + csharp, "a.A.Seed a.B.Seed"},
		{"c_sharp record", "a.cs", "record A " + csharp + "record struct B " + csharp, "a.A.Seed a.B.Seed"},
		{"c_sharp interface", "a.cs", "interface A " + csharp + "class B " + csharp, "a.A.Seed a.B.Seed"},
		{"java enum", "A.java", "enum E { X; static int seed() { return 1; } static int go() { return seed(); } }\nrecord R(int x) { static int go() { return seed(); } }\n", "A.E.seed unresolved_target"},
		{"java anonymous", "A.java", "class K { Object o = new Object() { int seed() { return 1; } int go() { return seed(); } }; int out() { return seed(); } }\n", "A.K.<anonymous@34>.seed constructor_call unresolved_target"},
		{"dart mixin", "a.dart", "mixin M { int seed() { return 1; } int go() { return seed(); } }\nint out() { return seed(); }\n", "a.M.seed unresolved_target"},
		{"dart extension", "a.dart", "extension X on int { int seed() { return 1; } int go() { return seed(); } }\nint out() { return seed(); }\n", "a.X.seed unresolved_target"},
		{"dart enum", "a.dart", "enum E { x; int seed() { return 1; } int go() { return seed(); } }\nint out() { return seed(); }\n", "a.E.seed unresolved_target"},
		{"dart parameter", "a.dart", "int seed() { return 1; }\nclass K { int go(int Function() seed) { return seed(); } }\n", "shadowed_binding"},
		{"groovy trait", "a.groovy", "trait T { int seed() { return 1 }\n int go() { return seed() } }\ndef out() { return seed() }\n", "a.<anonymous@8>.seed unresolved_target"},
		{"scala trait", "a.scala", "trait T { def seed(): Int = 1\n def go(): Int = seed() }\nobject O { def out(): Int = seed() }\n", "a.T.seed unresolved_target"},
		{"scala enum", "a.scala", "enum T { case X\n def seed(): Int = 1\n def go(): Int = seed() }\nobject O { def out(): Int = seed() }\n", "a.T.seed unresolved_target"},
		{"swift protocol", "a.swift", "protocol P { func seed() -> Int }\nfunc out() -> Int { return seed() }\n", "unresolved_target"},
		{"ruby class side", "a.rb", "class A\n def self.seed()\n  1\n end\n def self.go()\n  seed()\n end\n def run()\n  seed()\n end\nend\n", "a.A.seed unresolved_target"},
		{"ruby other receiver", "a.rb", "def A.seed()\n 1\nend\nseed()\n", "unresolved_target"},
		{"ruby singleton class", "a.rb", "class A\n class << self\n  def seed()\n   1\n  end\n end\n def run()\n  seed()\n end\nend\n", "unresolved_target"},
		{"ruby brace block", "a.rb", "Class.new { def seed; 1 end }\nseed()\n", "unresolved_target unresolved_target"},
		{"ocaml method", "a.ml", "let o = object method seed () = 1 method go () = seed () end\n", "unresolved_target"},
		{"ql module", "a.ql", "module M { predicate seed() { any() } predicate go() { seed() } }\npredicate out() { seed() }\n", "a.M.seed unresolved_target"},
		{"jsonnet field", "a.jsonnet", "local seed(x) = x;\n{ seed(x):: seed(x), go: seed(1) }\n", "a.seed a.seed"},
		{"jsonnet local", "a.jsonnet", "{ a: { local seed(x) = x, b: seed(1) }, c: seed(1) }\n", "a.<anonymous@0>.<anonymous@5>.seed unresolved_target"},
		{"julia struct", "a.jl", "struct Foo\n x\n seed() = 1\nend\ngo() = seed()\n", "unresolved_target"},
		{"julia module", "a.jl", "seed() = 1\nmodule B\n go() = seed()\nend\n", "unresolved_target"},
		{"perl packages", "a.pl", "package A;\nsub seed { return 1 }\npackage B;\nsub go { return seed() }\n", "unresolved_target"},
		{"perl package block", "a.pl", "sub seed { return 1 }\npackage A { sub go { return seed() } }\n", "unresolved_target"},
		{"solidity interface", "a.sol", "interface I { function seed() external; }\nfunction out() { seed(); }\n", "unresolved_target"},
		{"apex interface", "A.cls", "public class A { interface I { Integer seed(); } static Integer go() { return seed(); } }\n", "unresolved_target"},
		{"move modules", "a.move", "module 0x1::A { public fun seed(): u64 { 1 } }\nscript { fun main() { seed(); } }\n", "unresolved_target"},
		{"elixir protocol", "a.ex", "defmodule A do\n def seed(x), do: x\n defmodule B do\n  def go(x), do: seed(x)\n end\nend\n", "unresolved_target"},
	} {
		t.Run(tc.name, tc.check)
	}
}

// A base that the file does not show may have a member of any name, which would
// hide a function around the class. A base that the file shows settles it.
func TestBasesDecideWhatABareNameMeans(t *testing.T) {
	const kt, rb, cpp = "fun seed(): Int = 1\n", "def seed()\n 1\nend\n", "int seed() { return 1; }\n"
	const java, cs = "class O { static int seed() { return 1; }\n", "class O { static int Seed() { return 1; }\n"
	const scala, swift, sol = "object M { def seed(): Int = 1\n", "func seed() -> Int { return 1 }\n", "function seed() {}\n"
	for _, tc := range []callPlace{
		{"kotlin no base", "a.kt", kt + "class A { fun go(): Int = seed() }\n", "a.seed"},
		{"kotlin elsewhere", "a.kt", kt + "class A : B() { fun go(): Int = seed() }\n", "ambiguous_target"},
		{"kotlin generic", "a.kt", kt + "class A : B<Int>() { fun go(): Int = seed() }\n", "ambiguous_target"},
		{"kotlin known", "a.kt", kt + "open class B<T>\nclass A : B<Int>() { fun go(): Int = seed() }\n", "a.seed"},
		{"kotlin known chain", "a.kt", kt + "open class C : D()\nopen class B : C()\nclass A : B() { fun go(): Int = seed() }\n", "ambiguous_target"},
		{"kotlin circle", "a.kt", kt + "open class B : A()\nopen class A : B() { fun go(): Int = seed() }\n", "a.seed"},
		{"kotlin own", "a.kt", kt + "class A : B() { fun seed(): Int = 2\n fun go(): Int = seed() }\n", "a.A.seed"},
		{"kotlin object", "a.kt", kt + "val o = object : B { fun go(): Int = seed() }\n", "ambiguous_target"},
		{"kotlin entry", "a.kt", "enum class E { X { fun go(): Int = seed() };\n fun seed(): Int = 1 }\n", "a.E.seed"},
		{"kotlin receiver", "a.kt", kt + "fun String.go(): Int = seed()\n", "ambiguous_target"},
		{"kotlin every class", "a.kt", "fun hashCode(): Int = 1\nclass A { fun go(): Int = hashCode() }\n", "ambiguous_target"},
		{"kotlin data class", "a.kt", "fun copy(): Int = 1\nfun component1(): Int = 1\ndata class D(val x: Int) { fun go() { copy(); component1() } }\n", "ambiguous_target ambiguous_target"},
		{"kotlin companion base", "a.kt", "fun seed(): Int = 1\nclass C { companion object : Helper() { fun go(): Int = seed() } }\n", "ambiguous_target"},
		{"java no base", "O.java", java + "class A { int go() { return seed(); } } }\n", "O.O.seed"},
		{"java record accessor", "O.java", "class O { static int size() { return 1; } record Node(int size) { boolean e() { return size() == 0; } } }\n", "ambiguous_target"},
		{"java enum generated", "O.java", "class O { static int ordinal() { return 1; } enum E { A; int go() { return ordinal(); } } }\n", "ambiguous_target"},
		{"java elsewhere", "O.java", java + "class A extends B { int go() { return seed(); } } }\n", "ambiguous_target"},
		{"java interface", "O.java", java + "class A implements B { int go() { return seed(); } } }\n", "ambiguous_target"},
		{"java known", "O.java", java + "class B {}\n class A extends B { int go() { return seed(); } } }\n", "O.O.seed"},
		{"java anonymous", "O.java", java + "Object o = new B() { int go() { return seed(); } }; }\n", "ambiguous_target constructor_call"},
		{"java constant", "E.java", "enum E { X { int go() { return seed(); } };\n static int seed() { return 1; } }\n", "E.E.seed"},
		{"java every class", "O.java", "class O { public String toString() { return \"\"; }\n class A { String go() { return toString(); } } }\n", "ambiguous_target"},
		{"c_sharp no base", "a.cs", cs + "class A { int Go() { return Seed(); } } }\n", "a.O.Seed"},
		{"c_sharp elsewhere", "a.cs", cs + "class A : B { int Go() { return Seed(); } } }\n", "ambiguous_target"},
		{"c_sharp partial", "a.cs", cs + "partial class A { int Go() { return Seed(); } } }\n", "ambiguous_target"},
		{"cpp no base", "a.cpp", cpp + "struct A { int go() { return seed(); } };\n", "a.seed"},
		{"cpp elsewhere", "a.cpp", cpp + "struct A : public B { int go() { return seed(); } };\n", "ambiguous_target"},
		{"cpp known", "a.cpp", cpp + "struct B {};\nstruct A : public B { int go() { return seed(); } };\n", "a.seed"},
		{"cpp method outside", "a.cpp", cpp + "int S::go() { return seed(); }\n", "ambiguous_target"},
		{"cpp method outside known", "a.cpp", cpp + "struct S { int go(); };\nint S::go() { return seed(); }\n", "a.seed"},
		{"cpp forward", "a.cpp", cpp + "struct S;\nint S::go() { return seed(); }\n", "ambiguous_target"},
		{"cpp macro", "a.cpp", "#define SEED() 1\nstruct A : public B { int go() { return SEED(); } };\n", "a.SEED"},
		{"scala no base", "a.scala", scala + "class A { def go(): Int = seed() } }\n", "a.M.seed"},
		{"scala elsewhere", "a.scala", scala + "class A extends B with C { def go(): Int = seed() } }\n", "ambiguous_target"},
		{"scala known", "a.scala", scala + "class B\n class A extends B { def go(): Int = seed() } }\n", "a.M.seed"},
		{"scala self", "a.scala", scala + "trait A { self: B =>\n def go(): Int = seed() } }\n", "ambiguous_target"},
		{"swift no base", "a.swift", swift + "struct A { func go() -> Int { return seed() } }\n", "a.seed"},
		{"swift elsewhere", "a.swift", swift + "class A: B { func go() -> Int { return seed() } }\n", "ambiguous_target"},
		{"swift extension", "a.swift", swift + "extension A { func go() -> Int { return seed() } }\n", "ambiguous_target"},
		{"swift extension known", "a.swift", swift + "struct A {}\nextension A { func go() -> Int { return seed() } }\n", "a.seed"},
		{"swift other part", "a.swift", swift + "struct A { func go() -> Int { return seed() } }\nextension A { func seed() -> Int { return 2 } }\n", "ambiguous_target"},
		{"solidity no base", "a.sol", sol + "contract A { function go() public { seed(); } }\n", "a.seed"},
		{"solidity elsewhere", "a.sol", sol + "contract A is B { function go() public { seed(); } }\n", "ambiguous_target"},
		{"solidity known", "a.sol", sol + "contract B {}\ncontract A is B { function go() public { seed(); } }\n", "a.seed"},
		{"groovy elsewhere", "a.groovy", "class O { static int seed() { return 1 }\n static class A extends B { int go() { return seed() } } }\n", "ambiguous_target"},
		{"apex elsewhere", "O.cls", "public class O { static Integer seed() { return 1; }\n class A extends B { Integer go() { return seed(); } } }\n", "ambiguous_target"},
		{"ql elsewhere", "a.ql", "predicate seed() { any() }\nclass A extends B { predicate go() { seed() } }\n", "ambiguous_target"},
		{"ruby no base", "a.rb", rb + "class A\n def go()\n  seed()\n end\nend\n", "a.seed"},
		{"ruby elsewhere", "a.rb", rb + "class A < B\n def go()\n  seed()\n end\nend\n", "ambiguous_target"},
		{"ruby known", "a.rb", rb + "class B\nend\nclass A < B\n def go()\n  seed()\n end\nend\n", "a.seed"},
		{"ruby mixin", "a.rb", rb + "class A\n include B\n def go()\n  seed()\n end\nend\n", "ambiguous_target unresolved_target"},
		{"ruby module", "a.rb", rb + "module A\n def go()\n  seed()\n end\nend\n", "ambiguous_target"},
		{"ruby other receiver", "a.rb", rb + "def A.go()\n seed()\nend\n", "ambiguous_target"},
		{"python base", "a.py", "def seed():\n    return 1\nclass A(B):\n    def go(self):\n        return seed()\n", "a.seed"},
		{"js base", "a.js", "function seed() { return 1 }\nclass A extends B { go() { return seed() } }\n", "a.seed"},
		{"dart base", "a.dart", "int seed() { return 1; }\nclass A extends B { int go() { return seed(); } }\n", "a.seed"},
	} {
		t.Run(tc.name, tc.check)
	}
}

// The Groovy grammar cannot read implements, so the class may have any base.
func TestUnreadClassHeadLeavesItsCallsOpen(t *testing.T) {
	const text = "class O { static int seed() { return 1 }\n static class A implements B { int go() { return seed() } } }\n"
	callPlace{"groovy interface", "a.groovy", text, "ambiguous_target"}.means(t, workspace{"a.groovy": text})
}

// An import from outside the project means nothing in it, whatever folder, file
// or member has the same name.
func TestImportsFromOutsideMeanNothingInside(t *testing.T) {
	for _, tc := range []struct {
		callPlace
		same workspace
	}{
		{callPlace{"go package", "a.go", "package a\nimport \"log\"\nfunc g() { log.Seed() }\n", "import_binding"}, workspace{"log/log.go": "package log\nfunc Seed() {}\n"}},
		{callPlace{"js package", "a.js", "import { seed } from 'lodash'\nimport * as all from 'lodash'\nseed()\nall.seed()\n", "ambiguous_module ambiguous_module"}, workspace{"lodash.js": "export function seed() { return 1 }\n"}},
		{callPlace{"ts package", "a.ts", "import { seed } from 'lodash/fp'\nseed()\n", "ambiguous_module"}, workspace{"lodash/fp.ts": "export function seed() { return 1 }\n"}},
		{callPlace{"js passed on", "a.js", "import { seed } from './b'\nseed()\n", "ambiguous_module"}, workspace{"b.js": "export { seed } from 'lodash'\n", "lodash.js": "export function seed() { return 1 }\n"}},
		{callPlace{"rust crate", "src/a.rs", "use log::seed;\nfn g() { seed() }\n", "import_binding"}, workspace{"src/lib.rs": "mod a;\nmod log;\n", "src/log.rs": "pub fn seed() {}\n", "log.rs": "pub fn seed() {}\n"}},
		{callPlace{"cairo crate", "a.cairo", "use log::seed;\nfn g() { seed() }\n", "import_binding"}, workspace{"log.cairo": "pub fn seed() {}\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.checkWith(t, tc.same) })
	}
	inside := callPlace{"rust module", "src/lib.rs", "mod log;\nuse log::seed;\nfn g() { seed() }\n", "src.log.seed"}
	t.Run(inside.name, func(t *testing.T) { inside.checkWith(t, workspace{"src/log.rs": "pub fn seed() {}\n"}) })
}

// Local variables, destructured parameters, loop/catch/match bindings, and
// member fields hide an outer function of the same name within their reach.
func TestLocalBindingsHideOuterFunctions(t *testing.T) {
	t.Run("js param destructure", func(t *testing.T) {
		callPlace{"js param destructure", "a.js", "import { format } from \"./format\"\nfunction row({ format }) { return format(1) }\n", "shadowed_binding"}.checkWith(t, workspace{"format.js": "export function format(x) { return x }\n"})
	})
	t.Run("ts param destructure", func(t *testing.T) {
		callPlace{"ts param destructure", "a.ts", "import { format } from \"./format\"\nfunction row({ format }: { format: (x: number) => number }) { return format(1) }\n", "shadowed_binding"}.checkWith(t, workspace{"format.ts": "export function format(x: number) { return x }\n"})
	})
	t.Run("vue param destructure", func(t *testing.T) {
		callPlace{"vue param destructure", "a.vue", "<script>\nfunction format(x) { return x }\nfunction row({ format }) { return format(1) }\n</script>\n", "shadowed_binding"}.check(t)
	})
	for _, tc := range []callPlace{
		{"js var destructure", "a.js", "function load() { return 1 }\nfunction go(ctx) { const { load } = ctx; return load() }\n", "shadowed_binding"},
		{"js array destructure", "a.js", "function load() { return 1 }\nfunction go(xs) { const [load] = xs; return load() }\n", "shadowed_binding"},
		{"js for of", "a.js", "function load() { return 1 }\nfunction go(loaders) { for (const load of loaders) load() }\n", "shadowed_binding"},
		{"js for of expires", "a.js", "function load() { return 1 }\nfunction go(loaders) { for (const load of loaders) load(); return load() }\n", "a.load shadowed_binding"},
		{"js catch", "a.js", "function load() { return 1 }\nfunction go() { try {} catch (load) { load() } }\n", "shadowed_binding"},
		{"ts var destructure", "a.ts", "function load() { return 1 }\nfunction go(ctx: { load: () => number }) { const { load } = ctx; return load() }\n", "shadowed_binding"},
		{"go range", "a.go", "package a\nfunc check() {}\nfunc go(checks []func()) { for _, check := range checks { check() } }\n", "shadowed_binding"},
		{"go range expires", "a.go", "package a\nfunc check() {}\nfunc go(checks []func()) { for _, check := range checks { check() }\n check() }\n", "check shadowed_binding"},
		{"cpp auto", "a.cpp", "int seed() { return 1; }\nint go() { auto seed = [] { return 2; }; return seed(); }\n", "shadowed_binding"},
		{"cpp field", "a.cpp", "int seed() { return 1; }\nstruct A { int (*seed)(); int go() { return seed(); } };\n", "shadowed_binding"},
		{"cpp range for", "a.cpp", "int seed() { return 1; }\nvoid go(int xs) { for (auto seed : xs) { seed(); } }\n", "shadowed_binding"},
		{"kotlin val", "a.kt", "fun seed(): Int = 1\nfun go(): Int { val seed = { 2 }; return seed() }\n", "shadowed_binding"},
		{"kotlin field", "a.kt", "fun seed(): Int = 1\nclass A { val seed = { 2 }\n fun go(): Int = seed() }\n", "shadowed_binding"},
		{"swift let", "a.swift", "func seed() -> Int { return 1 }\nfunc go() -> Int { let seed = { 2 }; return seed() }\n", "shadowed_binding"},
		{"swift field", "a.swift", "func seed() -> Int { return 1 }\nstruct A { let seed = { 2 }\n func go() -> Int { return seed() } }\n", "shadowed_binding"},
		{"scala val", "a.scala", "object M { def seed(): Int = 1\n def go(): Int = { val seed = () => 2; seed() } }\n", "shadowed_binding"},
		{"scala field", "a.scala", "object M { def seed(): Int = 1\n class A { val seed = () => 2\n def go(): Int = seed() } }\n", "shadowed_binding"},
		{"rust for", "a.rs", "fn seed() -> i32 { 1 }\nfn go(xs: Vec<fn() -> i32>) { for seed in xs { seed(); } }\n", "shadowed_binding"},
		{"rust match", "a.rs", "fn seed() -> i32 { 1 }\nfn go(x: Option<fn() -> i32>) { match x { Some(seed) => { seed(); } None => {} } }\n", "shadowed_binding"},
	} {
		t.Run(tc.name, tc.check)
	}
}

// A declaration's name reaches only where the language puts it in scope:
// OCaml let without rec after itself, named function expressions only inside
// themselves, and block-scoped functions only inside their block.
func TestDeclarationReach(t *testing.T) {
	for _, tc := range []callPlace{
		{"ocaml non rec external", "a.ml", "let print_string s = print_string (String.trim s)\n", "unresolved_target unresolved_target"},
		{"ocaml non rec earlier", "a.ml", "let seed x = x\nlet seed x = seed x\n", "a.seed"},
		{"ocaml rec", "a.ml", "let rec seed x = seed x\n", "a.seed"},
		{"ocaml let in", "a.ml", "let seed x = x\nlet go x = let seed y = y in seed x\n", "a.go.seed"},
		{"js named fn expr", "a.js", "const api = {}\napi.fetch = function fetch(u) { return fetch(u) }\nfetch(1)\n", "a.fetch unresolved_target"},
		{"ts named fn expr", "a.ts", "const api: any = {}\napi.fetch = function fetch(u: number): number { return fetch(u) }\nfetch(1)\n", "a.fetch unresolved_target"},
		{"vue named fn expr", "a.vue", "<script>\nconst api = {}\napi.fetch = function fetch(u) { return fetch(u) }\nfetch(1)\n</script>\n", "a.fetch unresolved_target"},
		{"rust block fn", "a.rs", "fn seed() -> i32 { 1 }\nfn go(x: bool) -> i32 { if x { fn seed() -> i32 { 2 } return seed(); } seed() }\n", "a.go.seed a.seed"},
		{"js block fn", "a.js", "function seed() { return 1 }\nexport function go(x) { if (x) { function seed() { return 2 } seed() } return seed() }\n", "a.go.seed a.seed"},
		{"lua block fn", "a.lua", "function seed() return 1 end\nfunction go() do local function seed() return 2 end seed() end return seed() end\n", "a.go.seed a.seed"},
	} {
		t.Run(tc.name, tc.check)
	}
}
