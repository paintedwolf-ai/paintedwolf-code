---
name: apply-a-structural-codemod
description: Rewrite one repeated code shape across many files with a structural pattern, previewed before it is applied.
metadata:
  paintedwolf.any_of_tools: command
---

# Apply a structural codemod

1. State the exact code shape to replace, the intended replacement, and the narrowest directory or file set that can contain it. Do not begin from the repository root when a package or subtree is known.
2. {% if profile_can_request.command %}Load `command` with `request_tools(need="command")` first, then locate{% else %}Locate{% endif %} syntax-aware targets using supported language parsers where available (for example `python` AST/parser modules or structural search in `command`) after bounding candidate paths with `rg -n`. Never claim structural equivalence from raw text matches.
3. Inspect the exact matched line ranges and surrounding declarations before editing. If sites require different semantic judgments, stop treating the work as one codemod and use targeted edits instead.
4. Dry-run or print the proposed edits and verify that every site has the intended AST/syntax shape, with no missed variants, duplicated matches, formatting damage, generated or vendored paths, or changes outside the requested surface.
5. {% if profile_can_request.command %}After loading `command` with `request_tools(need="command")`, edit{% else %}Edit{% endif %} pinned files through `command` (`patch -p1 < diff.patch`, `sed -i 's/OLD/NEW/' FILE`, `awk`) or `python`, starting with one representative file before widening to the bounded target set. Report each committed effect and any partial failure.
6. {% if profile_can_request.command %}With `command` loaded via `request_tools(need="command")`, verify{% else %}Verify{% endif %} the resulting diff (`git diff` or `diff`){% if profile_has_recall_source_history %} and inspect `recall(record={view:"source.history",params:{mode:"mine"}})` for touched paths{% endif %}; do not clean or rewrite unrelated dirty files.
7. Run scoped verification and required project checks through offered execution tools. Report unmatched variants or unsupported syntax as remaining scope.

See [structural rewrite patterns](references/structural-rewrite.md) for syntax-aware target location, verification, and abort conditions.
