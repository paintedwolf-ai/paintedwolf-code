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

{% if profile_command_mutation != false %}- Inspect the relevant source before editing. Use quoted here-documents or `printf` redirects for new files; `patch`, `sed`, `awk`, `git apply`, or `jq`/`yq` preserving writes for targeted edits of existing content. On a conflict, inspect current state before retrying.
{% endif %}{% if profile_has_restore_version %}- `restore_version` restores a retained ledger version or removes a newly authored file; prefer it to hand-reverting.
{% endif %}{% if profile_command_mutation != false %}- For large files, use bounded `grep -n` and `sed -n` before changing scoped source; any delivered source read establishes the edit base; one `command` program can read then edit. Line numbers from {% if can_run.cat %}`cat -n` or {% endif %}`grep -n` are not file content: never copy them into new text.
- Use `CMD --help` for native command forms. Scope structural rewrites narrowly.
{% include "partials/large-file-write-discipline.md" %}{% endif %}
