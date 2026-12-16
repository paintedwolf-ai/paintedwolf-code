package grammar

// ModuleImport is a provider file defining f and a caller that binds the
// whole module, calls f through it and calls a member the provider lacks.
// NamedText is the same caller binding f and the missing member by name.
type ModuleImport struct {
	Lang, Provider, ProviderText, Caller, CallerText, NamedText string
}

var ModuleImports = []ModuleImport{
	{"javascript", "lib/b.js", "export function f() { return 1 }\n",
		"lib/m.js", "import * as b from './b.js';\nexport function g() { return b.f() }\nexport function h() { return b.missing() }\n",
		"import { f, missing } from './b.js';\nexport function g() { return f() }\nexport function h() { return missing() }\n"},
	{"typescript", "lib/b.ts", "export function f(): number { return 1 }\n",
		"lib/m.ts", "import * as b from './b.js';\nexport function g(): number { return b.f() }\nexport function h(): number { return b.missing() }\n",
		"import { f, missing } from './b.js';\nexport function g(): number { return f() }\nexport function h(): number { return missing() }\n"},
	{"python", "b.py", "def f():\n    return 1\n",
		"m.py", "import b\ndef g():\n    return b.f()\ndef h():\n    return b.missing()\n",
		"from b import f, missing\ndef g():\n    return f()\ndef h():\n    return missing()\n"},
	{"dart", "b.dart", "int f() => 1;\n",
		"m.dart", "import 'b.dart' as b;\nint g() => b.f();\nint h() => b.missing();\n",
		"import 'b.dart' show f, missing;\nint g() => f();\nint h() => missing();\n"},
	{"clojure", "b.clj", "(ns b)\n(defn f [] 1)\n",
		"m.clj", "(ns m (:require [b :as b]))\n(defn g [] (b/f))\n(defn h [] (b/missing))\n",
		"(ns m (:require [b :refer [f missing]]))\n(defn g [] (f))\n(defn h [] (missing))\n"},
	{"elixir", "b.ex", "defmodule B do\n  def f, do: 1\nend\n",
		"m.ex", "defmodule M do\n  alias B\n  def g, do: B.f()\n  def h, do: B.missing()\nend\n",
		"defmodule M do\n  import B, only: [f: 0, missing: 0]\n  def g, do: f()\n  def h, do: missing()\nend\n"},
}
