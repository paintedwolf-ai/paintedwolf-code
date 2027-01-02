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
| Known vulnerabilities in dependencies | Dependency scan (OSV-Scalibr) | [Lock files and manifests](#dependency-scanning) per language |
| Outline and syntax health of a change | Den source viewer; `command` file writes | Every listed language |
| Go to definition | Den editor | Every listed language: [what the name refers to](#what-a-name-refers-to), else the declarations with that name |
| Syntax highlighting | Den source viewer and diff | Every listed language |
| Package registry | Egress baseline and package-action review | [Package registries](#package-registries) |

## The list

`—` means no security rules are selected. JSP is also scanned as an embedded format.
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
| TSX | `tsx` | `typescript`, `ts` |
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
| Visual Basic | No security policy or editor grammar is selected. |

## Dependency scanning

The dependency scan reads resolved versions and compares them with the OSV
advisories of their ecosystem. It downloads the advisories of an ecosystem only
when the project has packages from it.

| Languages | Files | Advisories |
|-----------|-------|------------|
| C#, PowerShell | `packages.lock.json`, `packages.config`, `*.deps.json`, `project.assets.json` | NuGet |
| Dart | `pubspec.lock` | Pub |
| Elixir | `mix.lock` | Hex |
| Go | `go.mod`, `go.work`, `vendor/modules.txt` | Go |
| Java, Kotlin, Groovy, Scala, Clojure | `pom.xml`; Gradle lock file, verification metadata and version catalog | Maven |
| JavaScript, TypeScript, TSX, Vue | `package-lock.json`, `npm-shrinkwrap.json`, `yarn.lock`, `pnpm-lock.yaml`, `bun.lock`, `deno.json` | npm |
| PHP, Hack | `composer.lock` | Packagist |
| Python | `poetry.lock`, `uv.lock`, `pdm.lock`, `Pipfile.lock`, `pylock.toml`, `requirements.txt`, `pyproject.toml`, `setup.py`, `setup.cfg` | PyPI |
| Ruby | `Gemfile.lock`, `gems.locked` | RubyGems |
| Rust | `Cargo.lock` | crates.io |
| Swift | `Package.resolved` | SwiftURL |
| C, C++, Julia, Lua, OCaml, Perl, R | None. Their dependency files are reported as not scanned | — |
| Apex, Bash, Cairo, Circom, Common Lisp, Dockerfile, HCL / Terraform, HTML, JSON, Jsonnet, Move, PromQL, Protobuf, QL, Scheme, Solidity, XML, YAML | None, and their dependency files are not recognized | — |

A scan is complete only when each dependency file it recognizes was read whole
and its advisories were there. Every other file is named as a gap, and no finding
in it counts as fixed. `Cargo.toml`, a gemspec and a .NET project file state
ranges, so they are gaps unless a lock file in their folder or above it was read.

## Security rule scope

Languages marked `—` have no selected rules because ordinary evaluation,
serialization, queries, and schemas there do not establish an exploitable trust
boundary. Rules model declared
data flows and explicit unsafe configuration under same-file (`intrafile`)
analysis, and need a recognized boundary such as a registered route handler: an
object merely named `request`, or local CLI arguments, is not one. Cross-file
wrappers and unmodeled frameworks need more rules, not a lower threshold.

## Syntax-health boundary

A change is never refused for its syntax. The host's grammars trail their
languages, so a refusal would stop valid code, and an author who means a broken
intermediate state has no better judge than the language's own tools. The host
checks each text file after it is written, over its whole text, and the call's
result names what the check could not read and what of it is new. An older fault
is named only beside the changed lines. Landing a worker's result states the
same of the files it lands. A file without a supported grammar is not mentioned.
A check that reaches its time, size or depth limit says so; it never counts as a
verdict. Timeouts live in
[`source-parsing.yaml`](../lycaon/config/packs/painted-wolf/platform/host/source-parsing.yaml).

## What counts as a call

The call relations of the workspace database have one rule per language, tested
over every supported language. A special form, quoted data or the head of a
definition is not a call. Creating an object is a call; the database names its
type but never resolves it to a function of that name, except in JavaScript,
TypeScript, TSX and Vue, where classes and functions share their names. PromQL
functions are listed as calls, though PromQL cannot declare one.
A call is listed with a callee only when the language lets that name, at that
place, mean that declaration. A bare name does not reach a member where the
language asks for a receiver. An import from outside the project stays
unresolved, also when a file of the project has the same path. So do Go imports
of the project's own packages.

## What an import refers to

The workspace database binds a call in one file to a declaration in another
through the import between them. Each language has one rule for that, in
[`sourcegraph/graph`](../lycaon/internal/sourcegraph/graph). The rule reads the
files that the language's own tools read, and never guesses from the name of a
folder. A manifest that cannot be read is reported in `coverage`, and the
imports that it decides stay open.

| Languages | What decides the module | What is not followed |
|-----------|-------------------------|----------------------|
| Go | `go.mod`, `go.work`, local `replace`, `vendor`, `internal`, and the package clause | Build tags; packages outside the project |
| JavaScript, TypeScript, Vue | The relative path; `package.json` with `exports`, `imports` and workspaces; `tsconfig.json` and `jsconfig.json`; `require` and `module.exports` | Installed packages; aliases in the configuration of a bundler |
| Rust, Cairo | The crate and its module path; `Cargo.toml` or `Scarb.toml` with path and workspace dependencies; `pub use` | Names that a private `use a::*` brings in; `#[path]`; the crate path of a `#[macro_export]` macro |
| Python | The package layout with `__init__.py`, relative imports, and names that a module imports itself | `sys.path`, import roots set in `pyproject.toml`, `import *` |
| Dart | The relative path; `pubspec.yaml` with path dependencies and workspaces; `export` | An import without `show` or `as`; `export … hide` |
| Swift | The target directory of a Swift package | Targets with a `path` of their own; Xcode projects |
| Java, Kotlin, Groovy, Scala, C#, C++, PHP, Hack, Perl, Julia, Elixir, Clojure, Common Lisp, Scheme, Move | The package, namespace or module that the source declares | Whether the build of the calling project includes the declaring one. Two declarations of one name stay open |
| Solidity | The relative path | Remappings |
| Bash, C, Circom, Jsonnet, Lua, OCaml, PowerShell, QL, R, Ruby | Nothing: files are not linked through their imports | Every import; calls bind within a file only |

`capabilities` in the database names the import forms that bind no names, per
language. `packages` and `exports` have rows for the first three lines of the
table.

## What a name refers to

Go to definition and the workspace database's `calls` bind names with the same
rules per language: scopes, imports, packages and the types of the receiver. In
Terraform, Protocol Buffers and the document languages, go to definition follows
the references that `refs` lists. A test compares both over every language with
call relations. `calls` can leave a call open where go to definition answers,
because a write to a module from another file changes what runs, not what the
name refers to.

## Which files the workspace database reads

A listing takes the files that are neither hidden nor ignored and whose name or
first line states a supported language, so a script such as `bin/deploy` belongs
to it. Its history takes the same files.

A query that spells out a path reaches further. It reads a hidden or ignored
file, and it recognizes a language from the text as an outline does. Spelling
out a hidden or ignored directory reads the files in it. When a spelled path has
no supported language, is a symbolic link or may not be read, the answer is
marked incomplete.

## Scripts inside pages and components

One reader lists the scripts, styles and Vue event handlers of a file, and
outlines, symbol search and the workspace database all use that list. The
database has the functions and calls of every Vue script and handler. It has
none for HTML, whose relations describe the document itself. A script that is malformed or in an unsupported language is
reported as a gap and leaves the rest of the file readable.

Outlines and symbol search list what the scripts of HTML, Vue, Svelte and Astro
files declare, each script read once with its own grammar. Text that only looks
like a declaration is listed for files without a grammar alone.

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
