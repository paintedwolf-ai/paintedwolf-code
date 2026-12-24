package sourceparse

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A call in front of a body, such as in a default, runs where the language says
// and never means a name of that body unless the language lets it. A bare name
// reaches a member only in languages where members are in scope. want is the
// callee of each call, or the reason that it is left open.
func TestCallsMeanWhatTheirPlaceCanSee(t *testing.T) {
	for _, tc := range []struct{ name, path, text, want string }{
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
		t.Run(tc.name, func(t *testing.T) {
			base := workspace{tc.path: tc.text}
			assertStoredRows(t, base)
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
			if !slices.Equal(got, strings.Fields(tc.want)) {
				t.Errorf("calls mean %v, want %s", got, tc.want)
			}
		})
	}
}

func resolutionReasonsByPath(t *testing.T, snap relation.Snapshot) map[string]map[string]int {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]map[string]int{}
	for _, row := range snap.Tables["diagnostics"] {
		if optString(t, row, cols, "relation") != "calls" || reqString(t, row, cols, "stage") != "resolution" {
			continue
		}
		p := optString(t, row, cols, "path")
		if p == "" {
			continue
		}
		reason := reqString(t, row, cols, "reason")
		if reason == "unknown_result_use" || reason == "partial_provider" {
			continue
		}
		if out[p] == nil {
			out[p] = map[string]int{}
		}
		out[p][reason] += int(reqInt64(t, row, cols, "sites"))
	}
	return out
}
