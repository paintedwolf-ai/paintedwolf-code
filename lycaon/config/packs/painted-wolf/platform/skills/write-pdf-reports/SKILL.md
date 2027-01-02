---
name: write-pdf-reports
description: Write and verify PDF reports offline.
metadata:
  paintedwolf.any_of_tools: python
---

# Write PDF reports

Use bundled `python` to author and verify offline PDF reports without external converters. Python's own write authority governs whether a run may publish output files or is limited to read-only inspection: publish only where writing is authorized and retain the editable source; on read-only surfaces or postures, inspect existing PDFs and validate inputs without claiming authority to publish.

## Route and help

- **General offline PDF authoring:** use `fpdf2` with bundled DejaVu Unicode fonts. Query targeted Python help instead of guessing imports: `python(module="portablepython.help", args=["make a PDF report"])` for `fpdf2` authoring snippets and `python(module="portablepython.help", args=["inspect PDF links"])` for read-only `pypdf` verification snippets.{% if profile_command_external_exec %}
- **HTML/CSS print route:** for a supplied print template, existing HTML source, or explicitly styled HTML/CSS deliverable (including a new print-HTML report), use the authorized WeasyPrint CLI when available; an unconstrained fresh brief can also use print HTML on a capable machine when assessed for layout quality.{% endif %}

## Workflow

1. Structure the report with the exact claim label and URI near each claim and a labeled vector chart or table of sourced values. See [pdf-reports.md](references/pdf-reports.md) for briefing, data-exhibit, and final-file recipes.
2. Reopen the published PDF with `pypdf` to verify parsed page count, final text, numbers, and link destinations — never trust exit zero or raw-byte regexes alone.
3. Look at every page before you hand the file over. Extracted text shows neither empty space nor a broken table. {% if profile_command_external_exec and (profile_has_view_image or profile_can_request.view_image) %}Turn each page into a PNG with a program installed on this machine, such as `pdftoppm -png -r 80 report.pdf page`, or `sips -s format png report.pdf --out page.png` on macOS, which renders the first page only. {% if profile_has_view_image %}Open each PNG with `view_image`.{% else %}Load `view_image` with `request_tools(need="view_image")` and open each PNG with it.{% endif %} If no such program is installed, say that you have not seen the layout.{% else %}No tool you have here shows a PDF page, so say that you have not seen the layout.{% endif %}
4. On revision, edit the retained source, regenerate, and re-verify links on the pages where claims now appear.
