# Offline PDF report recipes

Use targeted Python help (`command(command="python3 -m portablepython.help '<query>'", python_runtime="bundled")`) rather than hand-typing boilerplate: query `"make a PDF report"` for runnable `fpdf2` authoring code, `"inspect PDF links"` or `"verify PDF report"` for read-only `pypdf` verification, and `"merge PDF"` for merging PDFs. For multiline authoring scripts, pass source with a quoted heredoc (`python3 - <<'EOF'`).

## 1. Briefing recipe

- **Page geometry and fonts:** set explicit page size (such as US Letter or A4) and margins, register bundled Unicode fonts (`/packages/fonts/DejaVuSans.ttf` and `/packages/fonts/DejaVuSans-Bold.ttf`), and add a footer with printed page numbers.
- **Readable hierarchy:** open with a clear title, key metrics or summary blocks, a concrete recommendation, and contiguous sections within any stated length limit.
- **Evidence placement:** preserve the exact claim label and URI near the claim (clickable link annotation plus readable text), and include a legible source list.

## 2. Data-exhibit recipe

- **Charts and tables:** use a labeled vector chart (for example, a standalone offline SVG generated with `pygal` with `js=[]` or a crisp embedded PNG via `PIL`) or a full-width table of sourced values with explicit units and column headers.
- **Pagination discipline:** when a table spans multiple pages, repeat the header row on every continued page, keep row values intact without overlapping or clipped borders, and verify right and bottom margins.

## 3. Final-file verification and revision recipe

- **Write authority boundary:** Python's own write authority governs publication. Where writing is authorized, publish the final PDF to an allowed destination and keep the editable source script and data so later revisions do not patch binary output. On surfaces or postures that only permit reads, limit runs to inspecting existing PDFs, validating source data, and checking layout logic without claiming authority to publish.
- **Parsed PDF checks (`pypdf`):** reopen the published file with `pypdf.PdfReader` and verify:
  - parsed page count (`len(reader.pages)` — never a raw-byte regular expression),
  - per-page headings, key metrics, and the final expected paragraph,
  - embedded images and fonts where required, and
  - link annotations (`/Annots` URIs) on the exact pages where each claim appears.
- **Visual inspection:** render dense pages and image-bearing pages to raster images when a rasterizer is available{% if profile_has_view_image %} and inspect them with `view_image`{% endif %}. If no rasterizer is available on the device, state explicitly which checks ran (parsed page count, extracted text, link destinations) and which visual checks did not run.
- **Revision loop:** edit the retained source, regenerate the PDF, and re-verify link annotations on the pages where claims appear after repagination.
