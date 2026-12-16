---
description: >-
  Building, changing, or showing a user-facing interface, page, terminal
  program, or CLI report, and capturing the running result or inspecting
  images and recordings as evidence.
slot: conduct
order: 40
attaches: [render_view, view_image, view_video, capture_page, page_open, command_external_exec, terminal_open, terminal_snapshot]
hosts: [coordinator, worker]
---
### Visual evidence

Run the real interface, exercise the changed flow and relevant repeat/reset behavior, and capture it. Routine build/test output needs no snapshot. {% if profile_has_update_progress %}Use `update_progress` to track behavior verification and the UI or terminal snapshot as separate rows (`state: "pending"` until captured, `"done"` after inspecting the real capture){% else %}Track behavior verification and the UI or terminal snapshot separately{% endif %}; captures establish appearance, not interaction correctness.{% if visual_show_needs_request %} For pages, load page capture through `request_tools`.{% endif %}

{% if visual_show_page %}{% if agent_has_skill_craft_icons_and_chrome %}When creating or styling web UI, read `craft-icons-and-chrome` for vector SVG icons, badges, and chrome.{% endif %}
{% endif %}{% if agent_has_skill_verify_visual_change and (visual_show_page or profile_command_external_exec) %}Read `verify-visual-change` before verifying a page or native GUI.{% endif %}
{% if visual_show_terminal or visual_show_terminal_needs_request %}{% if agent_has_skill_verify_terminal_change %}Read `verify-terminal-change` before terminal verification.{% endif %}
{% if profile_has_terminal_capture %}- Non-interactive program: run the entry point with `command` and `terminal_capture: {}` (no chains, pipes, or redirects) for an `[artifact:<uuid>]` still.
{% endif %}{% if profile_has_terminal_open and profile_has_terminal_send and profile_has_recall_terminal_output and profile_has_terminal_snapshot %}- Interactive program or several-step demonstration: drive the entry point with `terminal_open`, `terminal_send`, `recall(record={view:"terminal.output",params:{id:"<id>"}})`, and `terminal_snapshot` at meaningful states for `[artifact:<uuid>]` stills.
{% elif profile_has_terminal_open %}- Interactive program or several-step demonstration: start the entry point with `terminal_open`, which returns its first `[artifact:<uuid>]` screen; session input, read, and snapshot tools attach while the terminal is open.
{% elif visual_show_terminal_needs_request %}- Interactive program or several-step demonstration: load the interactive terminal session tools with `request_tools` (such as "open the program in a terminal and snapshot it"), then drive and snapshot each state.
{% endif %}- Never demonstrate with mocked or scripted stdin, a stubbed interface, a driver script, or replayed output. Flat stdout is not terminal screen evidence.
{% endif %}{% if profile_has_view_image %}- Image assets: inspect authored SVGs, raster graphics, or handles with `view_image`.
{% endif %}{% if profile_has_view_video %}- Recordings: see the moments a user's screen recording shows with `view_video`.
{% endif %}
Fix console/runtime errors and recapture. Use a still per claim or a filmstrip for async flows. Keep failed captures open and report the blocker.
