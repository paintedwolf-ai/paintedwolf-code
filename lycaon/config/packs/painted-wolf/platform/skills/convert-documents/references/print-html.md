# Print HTML rendering with WeasyPrint

Use `weasyprint` when rendering a supplied print template, an existing HTML source, or an explicitly styled HTML/CSS deliverable (including a new print-HTML report).

## Supported recipe

1. Confirm `weasyprint` is listed in the resolved host-resource header and declare `weasyprint` in `capability_request.host_resources` on the process start that runs it.
2. Keep the editable HTML/CSS source and already authorized relative local assets (images, stylesheets, fonts) in place; preserve relative asset resolution and the target output location.
3. Run the restricted protocol form:
   ```sh
   weasyprint --allowed-protocols file,data input.html output.pdf
   ```
   - Tested CLI: WeasyPrint `68.1`.
   - Normal process/file confinement and unapproved egress denial apply independently of CLI flags.
   - If the installed `weasyprint` version lacks `--allowed-protocols`, report the unsupported recipe and stop — never retry unrestricted.

## Post-render verification

WeasyPrint can exit zero even when a required relative image is missing or a print break clips content. After exit zero, verify:
- required local images actually appear in the rendered PDF,
- link destinations match expected URIs,
- parsed printed page count matches the layout (never rely on a raw-byte regex), and
- editable HTML/CSS sources and relative assets remain intact for revision.

## Missing renderer

Do not install WeasyPrint or other PDF engines unasked. When no HTML renderer is available, leave an accurate editable HTML/CSS source and report the rendering limitation explicitly; for a new offline PDF report without converters, use the portable Python authoring route instead.
