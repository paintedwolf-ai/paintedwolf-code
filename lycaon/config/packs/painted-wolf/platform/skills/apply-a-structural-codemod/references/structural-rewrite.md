# Structural rewrite reference

Maintained sources of truth: command help for text-search and patch syntax, `python` parser libraries for supported languages, and the project's own verification policy for completion. Tool confinement, write scope, mutation receipts, and structured rejection `Code:` values remain authoritative.

## Syntax-aware targeting

Never claim structural equivalence from raw text matches. Use supported language parsers where available (such as `ast` in `python` or parser-backed scripts) to verify node kind, enclosing declaration, arity, and exact line/byte spans before editing. {% if profile_can_request.command %}Call `request_tools(need="command")` first, then use `command` with `rg -n PATTERN PATH`{% else %}Use `command` with `rg -n PATTERN PATH`{% endif %} only to bound candidate files or when the target is a literal, comment, or formatting token rather than syntax shape.

## Safe rewrite loop

1. {% if profile_can_request.command %}Call `request_tools(need="command")`, then bound{% else %}Bound{% endif %} candidate paths with `rg -n` in `command`.
2. Locate syntax-aware targets with a supported parser where available and inspect the exact ranges.
3. Preview the proposed diff without modifying files and confirm every match has the intended syntax shape and no lookalike comments, strings, or unrelated declarations are touched.
4. Edit pinned files through `command` (`patch`, `sed`, `awk`) or `python`, reporting each committed effect and any partial failure.
5. {% if profile_can_request.command %}With `command` loaded via `request_tools(need="command")`, inspect{% else %}Inspect{% endif %} the resulting diff (`git diff`) and verify behavior with scoped checks.

Text-search counts are not structural match counts. Resolve ambiguous or unparseable matches before applying.

## Stop using one codemod when

- identical syntax has different meanings at different sites;
- the replacement needs type, import, data-flow, or runtime knowledge the syntax match does not establish;
- generated or vendored material dominates the matches;
- one capture would need a different replacement depending on its contents;
- parsing is unsupported or structurally incomplete for material in scope; or
- the preview touches any path or node outside the stated change.

Split along real semantic variants or use targeted edits. Do not compensate with a broader pattern.
