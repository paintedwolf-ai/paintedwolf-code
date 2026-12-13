---
name: write-pdf-reports
description: Write and verify PDF reports offline.
metadata:
  paintedwolf.any_of_tools: command
  paintedwolf.requires_bundled_python: "true"
---

# Write PDF reports

Use bundled Python through `command` (for example `python3 - <<'EOF'` for multiline scripts or `python_runtime: "bundled"` for `-m` modules) to author and verify offline PDF reports without external converters. Command write authority governs whether a run may publish output files or is limited to read-only inspection: publish only where writing is authorized and retain the editable source; on read-only surfaces or postures, inspect existing PDFs and validate inputs without claiming authority to publish.

## Route and help

- **General offline PDF authoring:** use `fpdf2` with bundled DejaVu Unicode fonts. Query targeted Python help instead of guessing imports: `command(command="python3 -m portablepython.help 'make a PDF report'", python_runtime="bundled")` for `fpdf2` authoring snippets and `command(command="python3 -m portablepython.help 'inspect PDF links'", python_runtime="bundled")` for read-only `pypdf` verification snippets.{% if profile_command_external_exec %}
- **HTML/CSS print route:** for a supplied print template, existing HTML source, or explicitly styled HTML/CSS deliverable (including a new print-HTML report), use the authorized WeasyPrint CLI when available; an unconstrained fresh brief can also use print HTML on a capable machine when assessed for layout quality.{% endif %}

## Workflow

1. Structure the report with the exact claim label and URI near each claim and a labeled vector chart or table of sourced values. See [pdf-reports.md](references/pdf-reports.md) for briefing, data-exhibit, and final-file recipes.
2. Reopen the published PDF with `pypdf` to verify parsed page count, final text, numbers, and link destinations — never trust exit zero or raw-byte regexes alone.
3. Use available raster inspection for dense pages and images{% if profile_has_view_image %} (`view_image`){% endif %}; if no raster renderer is available, report which checks ran and which visual checks did not.
4. On revision, edit the retained source, regenerate, and re-verify links on the pages where claims now appear.
