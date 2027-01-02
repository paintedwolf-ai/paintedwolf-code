# Motion evidence reference

## Filmstrip vs screenshot

| Claim | Capture mode | Cite |
|---|---|---|
| Static page, no drive script | default `capture: "screenshot"` | The single page handle |
| Ordering, post-async settlement, multi-step flow | `capture: "filmstrip"` with `actions` | Per-frame page handles (`frames[].evidence_handle` / `frame_index`) for "after step K" |
| Motion, flicker, late content, layout shift | `capture: "timeline"`, or `page_act` with `record` | The timeline summary's times and values |

N action steps produce N+1 settled frames (navigate idle + after each action). Do not cite only the final after-shot for a sequence claim.

## Timelines

Settled captures show where a page ends up, not what happened on the way. When the claim is about motion, a flash, a late element, or content that moves, record the drive: `page_act` with `record: {watch: [...], tail_ms: N}` (or `capture_page` with `capture: "timeline"`). The recording keeps painting frames for `tail_ms` after the last action so late effects are caught.

Read the `timeline` summary before the sheet:

- `visual_changes`, `visually_stable_at_ms`, and `still_changing_at_end` say when the page stopped changing. A page still changing at the end needs a longer `tail_ms`.
- `layout_shift.total` counts movement the user did not cause; `after_input` is movement within the browser's window after the drive's own input, which is usually expected.
- `watch[].jumps` gives each watched element's moves with their times; compare them with `actions[].start_ms`.
- `long_tasks` names main-thread stalls.

The sheet shows the start, the end, the last change, the moment after each action, and the largest changes, each labeled with its time.

## Recordings

For a screen recording or an attached video, read the attachment's overview sheet, then use `view_video` at the moments that matter: `times_ms` for exact moments, `start_ms` and `end_ms` with `count` for a window, and `crop` to read small text. Cite the frame times you looked at.
