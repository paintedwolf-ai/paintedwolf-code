package grammar

// ModuleImport is a provider file defining f and a caller that binds the
// whole module, calls f through it and calls a member the provider lacks.
type ModuleImport struct {
	Lang, Provider, ProviderText, Caller, CallerText string
}

var ModuleImports = []ModuleImport{
	{"javascript", "lib/b.js", "export function f() { return 1 }\n",
		"lib/m.js", "import * as b from './b.js';\nexport function g() { return b.f() }\nexport function h() { return b.missing() }\n"},
	{"typescript", "lib/b.ts", "export function f(): number { return 1 }\n",
		"lib/m.ts", "import * as b from './b.js';\nexport function g(): number { return b.f() }\nexport function h(): number { return b.missing() }\n"},
	{"python", "b.py", "def f():\n    return 1\n",
		"m.py", "import b\ndef g():\n    return b.f()\ndef h():\n    return b.missing()\n"},
	{"dart", "b.dart", "int f() => 1;\n",
		"m.dart", "import 'b.dart' as b;\nint g() => b.f();\nint h() => b.missing();\n"},
	{"clojure", "b.clj", "(ns b)\n(defn f [] 1)\n",
		"m.clj", "(ns m (:require [b :as b]))\n(defn g [] (b/f))\n(defn h [] (b/missing))\n"},
	{"elixir", "b.ex", "defmodule B do\n  def f, do: 1\nend\n",
		"m.ex", "defmodule M do\n  alias B\n  def g, do: B.f()\n  def h, do: B.missing()\nend\n"},
}
