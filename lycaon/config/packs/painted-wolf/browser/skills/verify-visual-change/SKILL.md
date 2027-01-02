---
name: verify-visual-change
description: Inspect the running UI and capture grounded artifacts for visible changes, requested receipts, or proposals.
---

# Verify a visual change

For a native GUI, the program itself must draw its snapshot: its code reads `APP_SNAPSHOT`, writes a PNG to that path, and exits with status 0. Nothing photographs its window. Check the source for this code first{% if profile_has_write_tools %} and add it if it is missing{% endif %}; [native app evidence](references/native-app-evidence.md) shows it per framework.{% if profile_command_external_exec %} Then build from the manifest directory. Run the built executable directly with `command` and `snapshot_capture: {}`. The host sets `APP_SNAPSHOT` and attaches the PNG after the exit; a program without the code opens its window and runs on. Inspect the capture before closing verification.{% else %} Inspect an existing app-produced PNG; launching the binary requires external execution.{% endif %}

1. Confirm this is a page/UI task or a requested visual receipt. If it is not, do not read this skill just because browser tools exist.
2. Choose `project_dir` only for a static or built export; choose the project's own loopback `url` for bundler, development-server, SSR, authenticated, or running-app behavior. The managed browser can reach that host-local port and cannot open public hosts. Never start a generic static server to manufacture evidence.
3. For layout intent before implementation, read the `mock-before-build` skill. A render is design intent, not evidence of a running page.
4. Treat visual verification as an active smoke test: drive the affected flow via `page_act` or the project harness, requiring observable state transitions (view navigation, DOM mutation, store update) under real input. Inspect console output and structural state, and {% if profile_has_write_tools %}fix issues before capturing{% else %}report the issues you find{% endif %}. For a one-shot claim, use `capture_page`; for stateful flows, hold the page with `page_open`, inspect with `page_snapshot`, drive with `page_act`, and close with `page_close`. A capture that is blank, broken, or inconsistent with structural evidence is a failed receipt. For multistep or async flows, use filmstrips or per-step snapshots rather than a final screenshot alone.
5. Pick the instrument by symptom:
   - Something looks wrong momentarily (flash, jump, layout shift): drive with `page_act` and add selectors to its recording options. Read the timeline summary first (visual changes, layout shift, watched jumps, stable time), then the sheet.
   - A control ignores clicks: read `reach` from `measure_page`, which names the covering or clipping element.
   - Data is missing, stale, or failing: read `network` and `errors` on the page result. Reproduce backend states with `route` fixtures instead of editing the app.
   - A user sent a screen recording: `view_video` at the moments in question.
6. For numeric layout, visibility, alignment, gap, size, position, overlap, or contrast claims, use `measure_page`. After a `page_open` / `page_act` flow, pass its page `id` so geometry is read from the exact driven state. Do not estimate geometry from a screenshot.
7. If a static capture has critical asset failures, switch to the project's running server. If live capture is unavailable, use `render_view` only as a clearly-labelled fallback and report runtime behavior as unverified. For standalone image files (.svg, raster), mockups, or visual handles, inspect them directly with `view_image`.
8. Stop a background project server with its process handle when the task is complete. {% if worker_leg %}The images reach the coordinator with your result; say in it what they show.{% else %}Present the images for the user by their artifact ids with `[artifact:<uuid>]` in your final answer; never embed them as Markdown image URLs.{% endif %}

See [page evidence](references/page-evidence.md), [motion evidence](references/motion-evidence.md), and [native app evidence](references/native-app-evidence.md) for capture binding, evidence distinctions, filmstrips and timelines, and framework patterns. A screenshot alone does not prove behavior.
