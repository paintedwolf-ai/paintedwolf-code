# Terminal evidence reference

Maintained sources of truth: `docs/tools.md` (Interactive exec) and `docs/grounding.md` (Surface verification). Capture built or changed terminal interfaces, including non-interactive CLI reports; routine test/build output alone needs no screen. Host approvals, confinement, secret guards, and grounding checks remain authoritative.

## Choose the runner

| Need | Runner | Evidence |
|---|---|---|
| Exit status, bounded stdout/stderr, non-interactive tests | `command` / `verify` | Command result; not a terminal-screen claim |
{% if profile_has_terminal_capture %}| One-shot terminal picture, including direct-network CLI output | `command` with `terminal_capture` | `tui#` terminal screen evidence plus optional visual `artifact_id` |
{% endif %}| Prompt, keyboard interaction, TTY-gated formatting, full-screen UI{% if not profile_has_terminal_capture %}, or one-shot screen when sealed capture is unavailable{% endif %} | `terminal_open` plus handle tools | `terminal_session#` terminal screen evidence from the virtual screen |
{% if profile_has_terminal_snapshot %}| Picture of a held terminal state | `terminal_snapshot` | `terminal_session#` terminal screen evidence plus optional visual `artifact_id` |
{% endif %}

{% if profile_has_terminal_capture %}`terminal_capture` runs the exact one-shot process inside a sealed PTY; it is not a pipe or a replay. {% endif %}Piping or redirecting a TUI through ordinary `command` removes the controlling terminal and cannot establish what its screen rendered. Do not use expect-style shell scripts, or patch the program's input inside its own runtime, as a substitute for the PTY tools.
{% if profile_has_terminal_capture %}
## Capture a sealed screen

1. Put the exact program argv, working directory, capability request, `terminal_capture`, size, and caption on one `command` call.
2. Use it when no input is needed and one settled screen establishes the claim. It is the required route when the action needs direct network authority, which cannot be held across turns.
3. Inspect the returned terminal state and screen. Cite its terminal evidence handle and present the visual artifact when useful.
4. Do not run a weaker second invocation for the screenshot, replay saved output, or print a prior result into another PTY.
{% endif %}
## Drive a held screen

1. Open with argv and an explicit working directory. Pin rows and columns when layout or wrapping is under review.
2. Read the initial virtual screen, cursor, dimensions, and busy state.
3. Send one bounded interaction at a time. Prefer named controls such as `Tab`, `Enter`, `Esc`, arrows, and `Ctrl-C`; send literal text only when it is non-secret.
4. {% if profile_has_recall_terminal_output and profile_has_terminal_snapshot %}Use `recall(record={view:"terminal.output",params:{id:"<id>"}})` for incremental output and `terminal_snapshot` for the assertable settled screen.{% elif profile_has_recall_terminal_output %}Use `recall(record={view:"terminal.output",params:{id:"<id>"}})` for incremental output; incremental output alone does not establish a settled screen.{% elif profile_has_terminal_snapshot %}Use `terminal_snapshot` for the assertable settled screen.{% else %}Inspect the terminal through the available terminal controls; incremental output alone does not establish a settled screen.{% endif %}
5. Retain snapshots before and after a transition when ordering or focus movement matters.
6. Close the handle after the receipt is captured.

Output quiescence is the settle boundary. A fixed delay neither proves idle nor explains a timeout.

## What the snapshot establishes

The virtual screen can establish rendered cells, cursor location, dimensions, and tool-reported busy state. It cannot establish native menus or dialogs outside the PTY, assistive-technology behavior, real terminal-emulator quirks, clipboard state, or pixels beyond the rendered-grid artifact. Report those as manual follow-up.

Never send known plaintext passwords, tokens, signing material, or other secrets with `terminal_send`. If an interactive prompt is the only supported input, use an opaque {% verbatim %}`{{paintedwolf-secret:…}}`{% endverbatim %} reference (`terminal_send` types into a live shell where only the reference resolves, not a secret variable); otherwise stop and ask for a safer non-agent entry path.
