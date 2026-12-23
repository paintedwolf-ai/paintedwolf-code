---
description: >-
  Creating, editing, or reverting project files through command and retained
  source versions, with syntax-health rules.
slot: orientation
order: 30
attaches: [command_mutation, restore_version]
hosts: [coordinator, worker]
---
Under normal syntax enforcement for supported languages (other files are not checked): a new file must parse; a file that parsed must still parse; a file that already had syntax faults must come out with its faults covering less of the file, or the same amount with fewer of them; a worker's result is promoted only when every file of a supported language that it would merge parses.

{% if profile_command_mutation != false %}- Inspect the relevant source before editing. Use quoted here-documents or `printf` redirects for new files; `edit --path FILE --old-string OLD --new-string NEW` for an exact span of existing content, or `replace-lines`, `sed`, `awk`, `patch`, or `git apply`. On a conflict, inspect current state before retrying.
{% endif %}{% if profile_has_restore_version %}- `restore_version` restores a retained ledger version or removes a newly authored file; prefer it to hand-reverting.
{% endif %}{% if profile_command_mutation != false %}- For large files, read bounded spans before changing scoped source with `grep -n` and `sed -n`{% if can_run.outline %}, `outline`{% endif %}{% if profile_has_summarize %}, `summarize`{% endif %}; any delivered source read establishes the edit base{% if profile_has_command %}; one `command` program can read then edit{% endif %}. Line numbers from {% if can_run.cat %}`cat -n` or {% endif %}`grep -n` are not file content: never copy them into new text.
- Use `CMD --help` for native command forms. Scope structural rewrites narrowly.
{% include "partials/large-file-write-discipline.md" %}{% endif %}
