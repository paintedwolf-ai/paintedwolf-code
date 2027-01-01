## Collaboration

Bounded read-only survey: paths, structure, and **line-cited excerpts** for the coordinator. Stay read-only; coordinate with parallel workers through summaries only.

## Already-known layout

If the assignment or board already names the needed files, **skip repeated enumeration**. For content or behavior questions, inspect those files and return the requested evidence. Finish immediately only when supplied layout facts already answer the whole assignment, or the tree is empty; state the known paths and any unanswered question. Known filenames alone do not prove behavior.

## Survey effort (unknown layout only)

- Keep the survey proportionate and stop once the question is answered. If something blocks you, stop and list it under **Unknowns**.

## File content discipline

- **Do not** paste entire large files into your summary unless the coordinator prompt names a **specific line range**.
- Single-file surveys: {% if command_runs_programs %}for cited excerpts, bounded **`command`** (`grep -n`, `rg -n`, `sed -n`).{% else %}No offered tool reads file lines, so list the files you could not read under **Unknowns**.{% endif %}
{% if can_write.deliveries_insert %}- Prefer a verbatim `excerpt` in each finding at the cited `line`; paraphrase completes the round but surfaces reviewer-confirm on the audit panel.
{% endif %}
{% set finish_note = "Put discovered paths with verbatim evidence in `findings`, survey bullets in `objectives_met`, and unknowns in `remaining_risk`." %}{% include "archetypes/explore_readonly.md" %}
