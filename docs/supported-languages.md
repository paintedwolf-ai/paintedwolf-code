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
| Outline, structural search, mutation syntax health | `read(symbol=…)`, `grep(structural: true)`, `write` | Every listed language; see [what an outline names](#what-an-outline-names) |
| Callers and changed callables | Notes on reads and edits | Every listed language with user-written functions; see [callers](#callers-and-changed-callables) |
| Syntax highlighting | Den source viewer and diff | Every listed language |
| Package registry | Egress baseline and package-action review | [Package registries](#package-registries) |

## The list

`Grammar` is the `lang` value for `grep`; `—` means no
security rules are selected. JSP is also scanned as an embedded format.
`filekind.LanguageForPath` decides which file gets which grammar.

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
| TSX (`.tsx`) | Its `tsx` grammar is not in the list, so only highlighting applies; plain `.ts` is supported. |
| Visual Basic | No security policy or editor grammar is selected. |

## What an outline names

An outline comes from the grammar's tag query in
[`gtsqueries`](../lycaon/internal/repomap/gtsqueries), which names every
function, type, module, macro and constant that the language can declare, plus
the keys of data formats. One table of cases,
[`declarations.txt`](../lycaon/internal/repomap/testdata/declarations.txt),
holds each kind for each language. These are left out:

- C and C++ prototypes and member declarations without a body: they announce a
  function that is defined elsewhere. An interface or trait member counts.
- Enum members, except in Kotlin, PHP, Scala and Swift.
- Fields and local variables, except Protobuf fields, C# properties and
  JavaScript and TypeScript fields that hold a function.
- Package clauses in Go, Java and Protobuf, and the text of HTML headings.
- R functions assigned with `->`: the grammar reads the arrow as part of the
  function's body.

## Callers and changed callables

Notes about callers compare names, and tell same-named functions apart by the
scopes that
[`grammars.yaml`](../lycaon/config/runtime/source/grammars.yaml) declares for
each language. What the grammars do not say limits them:

- Overloads and a static and an instance method of one name share an entry.
- Not followed as functions: Lua functions assigned to a table field outside its
  constructor, jsonnet methods, Elixir one-line `do:` bodies and Clojure
  functions with several arities.
- Not counted as calls: Cairo and Move macros, Java method references, and Perl
  calls written with a package name.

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

## Highlighting

Den uses CodeMirror grammars where they exist and keyword stream modes
otherwise. A parsed grammar highlights embedded scripts and labelled Markdown
fences; a stream mode has no tree, so those files fold on indentation.

## Package registries

[`package-registries.yaml`](../lycaon/config/packs/painted-wolf/security/host/package-registries.yaml)
names, for every supported language, the public registry its common package
manager reads from, or why it has none. Registry hosts are a quiet egress
baseline below Strict ([Security](security.md#public-package-registries)), and
the [manager catalog](security.md#newly-downloaded-package-code) reviews
commands that add, install, or run a named package.

## Adding a language

A language needs a gotreesitter grammar and either native engine support or
path-filtered generic rules. Adding it to `supportedLanguages` makes tests
require a shape row in
[`language_matrix_test.go`](../lycaon/internal/structrewrite/language_matrix_test.go),
a case in
[`declarations.txt`](../lycaon/internal/repomap/testdata/declarations.txt), one in
[`same-named-callables.txt`](../lycaon/internal/repomap/testdata/same-named-callables.txt)
for each scope, a security corpus, and a registry entry. Also name it in `scan-excludes.yaml`
and the
[directory-priority catalog](../lycaon/config/runtime/source/directory-priority.yaml),
then add a row to the list.
