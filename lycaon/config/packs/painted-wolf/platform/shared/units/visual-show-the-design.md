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

{% if visual_show_available %}Run the real interface, exercise the changed flow and relevant repeat/reset behavior, and capture it. Routine build/test output needs no snapshot. {% if can_write.plan_update %}Keep the behavior check and the UI or terminal snapshot as separate rows of the plan, the snapshot `pending` until you have looked at the real capture{% else %}Track the behavior check and the UI or terminal snapshot separately{% endif %}; captures establish appearance, not interaction correctness.{% if visual_show_needs_request %} For pages, load {% if profile_can_request.page_open %}`page_open` to exercise the page{% if profile_can_request.capture_page %}, or `capture_page` for one state,{% endif %}{% else %}page capture{% endif %} through `request_tools`.{% endif %}{% endif %}

{% if visual_show_page %}{% if agent_has_skill_craft_icons_and_chrome %}When creating or styling web UI, read `craft-icons-and-chrome` for vector SVG icons, badges, and chrome.{% endif %}
{% endif %}{% if agent_has_skill_verify_visual_change and (visual_show_page or profile_command_external_exec) %}Read `verify-visual-change` before verifying a page or native GUI.{% endif %}
{% if visual_show_terminal or visual_show_terminal_needs_request %}{% if agent_has_skill_verify_terminal_change %}Read `verify-terminal-change` before terminal verification.{% endif %}
{% if profile_has_terminal_capture %}- Non-interactive program: run the entry point with `command` and `terminal_capture: {}` (no chains, pipes, or redirects) for an `[artifact:<uuid>]` still.
{% endif %}{% if profile_has_terminal_open and profile_has_terminal_send and profile_has_terminal_read and profile_has_terminal_snapshot and profile_command_external_exec != false %}- Interactive program or several-step demonstration: drive the entry point with `terminal_open`, `terminal_send`, `terminal_read`, and `terminal_snapshot` at meaningful states for `[artifact:<uuid>]` stills.
{% elif visual_show_terminal_needs_request %}- Interactive program or several-step demonstration: load the interactive terminal session tools with `request_tools` (such as "open the program in a terminal and snapshot it"), then drive and snapshot each state.
{% endif %}- Never demonstrate with mocked or scripted stdin, a stubbed interface, a driver script, or replayed output. Flat stdout is not terminal screen evidence.
{% endif %}{% if profile_has_view_image %}- Image assets: inspect authored SVGs, raster graphics, or handles with `view_image`.
{% endif %}{% if profile_has_view_video %}- Recordings: see the moments a user's screen recording shows with `view_video`.
{% endif %}
{% if visual_show_available %}Fix console/runtime errors and recapture. Use a still per claim or a filmstrip for async flows. Keep failed captures open and report the blocker.{% endif %}
