# Supported languages

Painted Wolf Code edits other people's codebases, so language support is a
product answer. Editor support and security coverage are separate axes, and a
rule count measures the tested rule selection, not vulnerability detection.

The list is `filekind.SupportedLanguages()` in
[`filekind/supported.go`](../lycaon/internal/filekind/supported.go); the
security selection is
[`opengrep-gates.yaml`](../lycaon/config/runtime/scanners/opengrep-gates.yaml),
with vulnerable and safe examples for every rule in the
[language corpus](../lycaon/test/testdata/opengrep).

## Capability matrix

| Capability | Tool | Coverage |
|------------|------|----------|
| Security findings | `scan_*` (OpenGrep rules) | Languages with a scan path |
| Outline, structural search and rewrite, mutation syntax health | `read(symbol=…)`, `grep(structural: true)`, `code_rewrite`, `write` | Every listed language |
| Syntax highlighting | Den source viewer and diff | Every listed language |
| Package registry | Egress baseline and package-action review | [Package registries](#package-registries) |

## The list

`Grammar` is the `lang` value for `grep` and `code_rewrite`; `—` means no
security rules are selected. JSP is also scanned as an embedded format.
`filekind.Detect` decides which file gets which grammar: by its name, else by
its first line, and for a single file also by its text.

| Language | Grammar | OpenGrep scan path |
|----------|---------|---------------|
| Apex | `apex` | `apex` |
| Bash | `bash` | `bash`, `sh` |
| C | `c` | `c` |
| C# | `c_sharp` | `c#`, `csharp` |
| C++ | `cpp` | `c++`, `cpp` |
| Cairo | `cairo` | bundled generic account rules |
| Circom | `circom` | `circom` |
| Clojure | `clojure` | `clojure` |
| Common Lisp | `commonlisp` | — |
| Dart | `dart` | `dart` |
| Dockerfile | `dockerfile` | `docker`, `dockerfile` |
| Elixir | `elixir` | `elixir`, `ex` |
| Go | `go` | `go`, `golang` |
| Groovy | `groovy` | `groovy` |
| Hack | `hack` | `hack` |
| HCL / Terraform | `hcl` | `hcl`, `terraform`, `tf` |
| HTML | `html` | script projection |
| JSON | `json` | `json` |
| Java | `java` | `java` |
| JavaScript | `javascript` | `javascript`, `js` |
| Jsonnet | `jsonnet` | `jsonnet` |
| Julia | `julia` | `julia` |
| Kotlin | `kotlin` | `kotlin`, `kt` |
| Lua | `lua` | — |
| Move | `move` | `move_on_aptos` rules; no Sui security model |
| OCaml | `ocaml` | — |
| Perl | `perl` | bundled `generic` rules¹ |
| PHP | `php` | `php` |
| PowerShell | `powershell` | bundled `generic` rules¹ |
| PromQL | `promql` | — |
| Protobuf | `proto` | — |
| Python | `python` | `python`, `py`, `python2`, `python3` |
| QL (CodeQL) | `ql` | — |
| R | `r` | `r` |
| Ruby | `ruby` | `ruby` |
| Rust | `rust` | `rust` |
| Scala | `scala` | `scala` |
| Scheme | `scheme` | — |
| Solidity | `solidity` | `solidity`, `sol` |
| Swift | `swift` | `swift` |
| TypeScript | `typescript` | `typescript`, `ts` |
| Vue | `vue` | script projection + generic template rules |
| XML | `xml` | `xml` |
| YAML | `yaml` | `yaml` |

¹ These rules use OpenGrep's path-scoped `generic` matcher.

Rule selection and grammar detection may disagree: the Perl rules also scan
`.cgi` files, which the editor resolves to `bash`.

### Not supported

| Language | Why |
|----------|-----|
| TSX (`.tsx`) | Its `tsx` grammar is not in the list. It gets highlighting, outlines and structural search, but no mutation syntax verdict, SQL source relations or security rules; plain `.ts` has them all. |
| Visual Basic | No security policy or editor grammar is selected. |

## Security rule scope

Languages marked `—` have no selected rules because ordinary evaluation,
serialization, queries, and schemas there do not establish an exploitable trust
boundary. Rules model declared
data flows and explicit unsafe configuration under same-file (`intrafile`)
analysis, and need a recognized boundary such as a registered route handler: an
object merely named `request`, or local CLI arguments, is not one. Cross-file
wrappers and unmodeled frameworks need more rules, not a lower threshold.

## Syntax-health boundary

The host parses a mutation's complete candidate buffer, not only the
replacement: new and clean files must stay clean, and a broken file accepts only
strict improvement. A timeout or parser limit is an unavailable verdict that
rejects the write, never a silent bypass, and a partial tree never establishes
valid syntax. Overlay promotion requires a clean final merge plan. Files without
a supported grammar stay writable without a verdict. Timeouts live in
[`source-parsing.yaml`](../lycaon/config/packs/painted-wolf/platform/host/source-parsing.yaml).
An explicit `syntax_override_reason` skips final validation for one invocation
and records why; prompts and recovery advice never suggest it.

## What counts as a call

The call relations of the workspace database have one rule per language, tested
over every supported language. A special form, quoted data or the head of a
definition is not a call. Creating an object is a call; the database names its
type but never resolves it to a function of that name, except in JavaScript,
TypeScript and Vue, where classes and functions share their names. PromQL
functions are listed as calls, though PromQL cannot declare one.

A call is listed with a callee only when the language lets that name, at that
place, mean that declaration. A local variable, parameter, destructured name,
loop or catch binding, or member field that hides an outer function leaves the
call open (`shadowed_binding`), as does any binding form the parser could not
read. A declaration reaches only where the language puts it in scope — for
example, inside its own block, only inside a named function expression, or after
a non-recursive `let` in OCaml. A bare name does not reach a member where the
language asks for a receiver, and an unseen base type, mixin or language-generated
member leaves an outer match open (`ambiguous_target`). An import from outside
the project stays unresolved, also when a file of the project has the same path;
so do Go imports of the project's own packages.

## Which files the workspace database reads

A listing takes the files that are neither hidden nor ignored and whose name or
first line states a supported language, so a script such as `bin/deploy` belongs
to it. Its history takes the same files.

A query that spells out a path reaches further. It reads a hidden or ignored
file, and it recognizes a language from the text as an outline does. Spelling
out a hidden or ignored directory reads the files in it. When a spelled path has
no supported language, is a symbolic link or may not be read, the answer is
marked incomplete.

## Scripts inside Vue files

The workspace database has the functions and calls of every script and event
handler of a Vue file. It has none for HTML, whose relations describe the
document itself. A script that is malformed or in an unsupported language is
reported as a gap and leaves the rest of the file readable.

## Highlighting

Den uses CodeMirror grammars where they exist and keyword stream modes
otherwise. A parsed grammar highlights embedded scripts and labelled Markdown
fences; a stream mode has no tree, so those files fold on indentation.

## Scripts inside pages and components

Outlines, symbol search and the workspace map list what the scripts of HTML,
Vue, Svelte and Astro files declare, beside what the page itself declares. Each
script is read once with its own grammar, so it lists the same as a file of its
own. A script that is malformed, in an unsupported language or past a limit of the
parser marks the file as read in part and leaves the rest of it.

Markdown is read for its headings with the parser that renders reports, inside
the same time limit as every other file.

## Package registries

[`package-registries.yaml`](../lycaon/config/packs/painted-wolf/security/host/package-registries.yaml)
names, for every supported language, the public registry its common package
manager reads from, or why it has none. Registry hosts are a quiet egress
baseline below Strict ([Security](security.md#public-package-registries)), and
the [manager catalog](security.md#newly-downloaded-package-code) reviews
commands that add, install, or run a named package.

## Adding a language

A language needs a gotreesitter grammar and either native engine support or
path-filtered generic rules. Add an entry with `structural_navigation: true` to
[`grammars.yaml`](../lycaon/config/runtime/source/grammars.yaml), which puts the
grammar in the supported list. Add `embedded_scripts: true` when its documents
hold scripts, as HTML and Vue do.

A supported grammar makes tests require a shape row in
[`language_matrix_test.go`](../lycaon/internal/structrewrite/language_matrix_test.go),
a security corpus, and a registry entry. Also name it in `scan-excludes.yaml`
and the
[directory-priority catalog](../lycaon/config/runtime/source/directory-priority.yaml),
then add a row to the list.
