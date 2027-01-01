# Structural rewrite reference

Maintained sources of truth: command help for search and `sed` syntax, and the project's own verification policy for completion. Tool confinement, write scope, mutation receipts, and structured rejection `Code:` values remain authoritative.

## Match shape

Match enough surrounding syntax to name one construct: the receiver, the call name and its opening delimiter, not a bare identifier. Capture the text that must survive and use it again in the replacement.

```text
sed -E 's/\bold_api\(([^()]*)\)/new_api(\1)/g' PATH | diff -u PATH -
```

A regular expression does not balance nested delimiters and does not tell code from strings and comments. When an argument can contain a call, a string with a delimiter, or a line break, {% if profile_has_python %}use a Python program that scans to the matching delimiter; for Python source, locate the nodes with the `ast` module and replace their exact spans.{% else %}do not use one expression for all sites: change those sites one at a time.{% endif %}

## Safe rewrite loop

1. Bound candidate paths with text search.
2. Inspect representative source and choose one match.
3. Preview the program's output against each path with `diff -u`.
4. Compare the changed sites with the search result; explain every site in one and not the other.
5. Apply exactly the reviewed program to exactly the reviewed paths.
6. Inspect the resulting diff and verify behavior.

## Stop using one codemod when

- identical syntax has different meanings at different sites;
- the replacement needs type, import, data-flow, or runtime knowledge the match does not establish;
- generated or vendored material dominates the matches;
- one capture would need a different replacement depending on its contents; or
- the preview touches any path or site outside the stated change.

Split along real semantic variants or use targeted edits. Do not compensate with a broader match.
