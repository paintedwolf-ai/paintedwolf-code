---
name: write-pdf-reports
description: Write and verify PDF reports offline.
metadata:
  paintedwolf.any_of_tools: python
---

# Write PDF reports

Use bundled `python` to author and verify offline PDF reports without external converters. Python's own write authority governs whether a run may publish output files or is limited to read-only inspection: when writing is permitted, publish to an authorized output path and retain the editable source for revision; on surfaces or postures that permit reads only, limit runs to inspecting existing PDFs, verifying page counts, text, and links, and validating inputs without claiming authority to publish.

## Choosing the route

- **General offline PDF authoring:** use `fpdf2` with the bundled DejaVu Unicode fonts. Query targeted Python help (`python(module="portablepython.help", args=["make a PDF report"])`) for runnable `fpdf2` and `pypdf` snippets instead of guessing imports.{% if profile_has_command %}
- **Supplied print template, existing HTML source, or explicitly styled HTML/CSS deliverable:** use the authorized WeasyPrint CLI route when a print-HTML converter is available on this device, including for a new report. An unconstrained fresh brief can also be delivered with print HTML on a capable machine; assess the final artifact on layout quality either way.{% endif %}

## Workflow

1. **Structure the report and evidence.** Keep the exact claim label and URI near each claim, and present quantitative comparisons as a labeled vector chart or a table of sourced values. See [pdf-reports.md](references/pdf-reports.md) for briefing, data-exhibit, and final-file recipes.
2. **Author or inspect within write authority.** Where writing is authorized, generate the PDF from a retained editable source; on read-only surfaces, inspect existing PDFs and validate inputs without publishing output files.
3. **Reopen and verify the published PDF.** Never treat a zero exit status or raw-byte regex as proof of layout. Reopen the file with `pypdf` to verify parsed page count, final expected text, numbers, and link destinations.
4. **Run visual checks when available.** Use available raster inspection for dense pages and images{% if profile_has_view_image %} (inspect rendered page images with `view_image`){% endif %}. If no raster renderer is available, report explicitly which checks ran and which visual checks could not run.
5. **Revise from the retained source.** On revision, edit the retained source, regenerate, and re-verify links on the actual pages where claims now appear.
