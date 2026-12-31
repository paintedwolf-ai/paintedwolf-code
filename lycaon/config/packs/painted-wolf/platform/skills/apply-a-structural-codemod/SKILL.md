---
name: apply-a-structural-codemod
description: Rewrite one repeated code shape across many files with one reviewed program, previewed before it is applied.
---

# Apply a structural codemod

1. State the exact code shape to replace, the intended replacement, and the narrowest directory or file set that can contain it. Do not begin from the repository root when a package or subtree is known.
2. List candidate paths with `grep -rln` and inspect representative source. Text matches locate candidates; reading them establishes that they have the shape.
3. Refine the match until every inspected site has the same intended meaning. If sites require different semantic judgments, stop treating the work as one codemod and use bounded edits instead.
4. Write the rewrite as one small program over an explicit list of paths: `sed` for a shape that stays on one line, Python for one that spans lines or carries captured text.
5. Preview it without writing: send the program's output for each path to `diff -u PATH -`. Repeat the preview after changing the match or the paths.
6. Review the complete preview for missed variants, duplicated captures, formatting damage, generated or vendored paths, and changes outside the requested surface. An unexpectedly empty or large preview is a reason to fix the match, not to apply it.
7. Apply exactly the reviewed program with `sed -i` or the same Python writing its result. Inspect the resulting diff for the touched paths; do not clean or rewrite unrelated dirty files.
8. Run scoped verification and required project checks through offered execution tools. Report unmatched variants as remaining scope.

See [structural rewrite patterns](references/structural-rewrite.md) for matching, capture preservation, and abort conditions.
