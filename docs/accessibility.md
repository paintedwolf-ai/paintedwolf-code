# Accessibility

The accessibility contract for Den's chrome on macOS and Linux: text size, layout resilience, screen reader semantics (VoiceOver on macOS, Orca on Linux), Spoken Content, hover tips, focus and reduced motion.

**See also:** [Den](den.md#accessibility) · [Keyboard shortcuts](keyboard-shortcuts.md) · [In-view find](den.md#in-view-find) · [Dev tasks](dev-tasks.md#den-harness-llm-drivable-stack)

**Machine truth:** [`platform/accessibility-macos-invariants.test.ts`](../lycaon-den/src/platform/accessibility-macos-invariants.test.ts) · [`platform/accessibility-axe-smoke.test.tsx`](../lycaon-den/src/platform/accessibility-axe-smoke.test.tsx) · [`styling/spoken-content-a11y.test.ts`](../lycaon-den/src/styling/spoken-content-a11y.test.ts) · [`styling/focus-motion-a11y.test.ts`](../lycaon-den/src/styling/focus-motion-a11y.test.ts) · [`platform/desktop/accessibility-text-size.ts`](../lycaon-den/src/platform/desktop/accessibility-text-size.ts) · [`platform/desktop/system-appearance.ts`](../lycaon-den/src/platform/desktop/system-appearance.ts) · [`styling/ui-chrome.ts`](../lycaon-den/src/styling/ui-chrome.ts)

## Scope

Accessibility work enables assistive features on the shipped product. It is not a redesign: add semantics, names, live regions, focus traps, rem scaling and min-heights that prevent clipping; do not restyle the shell, restack the information architecture, invent an accessibility theme or reduce density. Grow hit targets only as text scale or the 24 px floor requires. Reuse existing commands and flows rather than adding accessibility-only paths.

There is no separate accessibility mode. Den follows the operating system's preferences (text size, increased contrast, reduced motion) on the ordinary interface, and VoiceOver, Orca and Spoken Content work on the real transcript. A mode would fork every surface into a second, less tested product; following OS facts keeps one product that the person's existing settings already configure.

Semantics come before restyling. Names come from wire and catalog fields (session title, tool id, worker agent type), never from classifying visible prose ([No heuristics](../AGENTS.md#no-heuristics)). Status pairs color with text, never color alone.

## Text size

Text size multiplies the OS scale rather than overriding it, so a reader who set the system preference keeps it and can still ask this one app for more. **Settings → Display → Text size** holds the app factor, and its hint says what the host adds ([`text-scale-prefs.ts`](../lycaon-den/src/settings/appearance/text-scale-prefs.ts)). All type is in `rem` against a root sized by `--den-text-scale`, so one variable rescales the whole interface live, and every font size resolves to a rung of the type ladder (`accessibility-macos-invariants.test.ts`).

### macOS text size signal

macOS follows System Settings → Accessibility → Display → **Text size**. That slider is published as a content-size category, which the native font APIs do not track, so the shell reads the category itself ([`accessibility_text_size.rs`](../lycaon-den/src-tauri/src/windows/accessibility_text_size.rs)) and maps it to a scale with the default size as `1.0`. The payload carries a monotonic revision so a launch snapshot can never overwrite a live change. No cap is applied; layout resilience absorbs the largest category.

### Linux desktop preferences

On Linux, preferences come from the desktop Settings portal (`org.freedesktop.portal.Settings`), read by a separate observation-only helper and reduced to typed facts ([`linux_desktop_settings.rs`](../lycaon-den/src-tauri/src/windows/linux_desktop_settings.rs)). A fact the desktop does not expose is absent, and the app says so rather than inventing a preference; a denied or failed source leaves the last known appearance rather than a guessed one. The helper runs outside the protected launch namespace because the portal identifies its caller from the process root, which that namespace hides.

WebKitGTK applies the desktop text scaling factor itself as device scale, so the host reports the factor's presence but never multiplies it in again; the app factor multiplies on top exactly as on macOS. When the desktop reports no factor, the app's Text size is the only text size control. High contrast comes from the portal's `contrast` or GNOME's high-contrast setting; accent color from the portal or KDE. Reduced motion comes from GTK's animation preference through `prefers-reduced-motion`, so it needs no host bridge. No Linux desktop exposes reduced transparency.

### Contrast, transparency and accent

The web views do not expose macOS **Increase contrast**, **Reduce transparency** or the accent color to CSS dependably, so the host reads them and Den follows host facts rather than media queries ([`system_appearance.rs`](../lycaon-den/src-tauri/src/windows/system_appearance.rs)). Increased contrast re-derives theme tokens to fixed contrast floors against the theme background ([`theme-adjustments.ts`](../lycaon-den/src/contributions/theme-adjustments.ts)) rather than switching to a separate theme, so every theme stays itself and becomes more legible. Reduced transparency replaces blurred chrome with its opaque surface. The accent rebuilds the theme's accent family so selection and labels stay legible. Adjustments land as inline properties on the root, where the theme lands, so no later stylesheet silently undoes them.

## Layout resilience rules

At the largest text size and the minimum window width:

- Text-bearing rows use `min-height` in `em` or `rem`, never a fixed `px` height, and a glyph from the type ladder sits in a `rem` box.
- Interactive controls have at least a 24×24 CSS px target (WCAG 2.2 SC 2.5.8), growing with text.
- Rows may grow vertically; prefer wrap or ellipsis over clipping.
- Sticky shell and composer chrome never obscure a focused control (WCAG 2.2 SC 2.4.11).
- `overflow: hidden` to hide clipped text instead of raising the row's height is forbidden.

## Screen readers

The shell exposes landmarks (a named main navigation, `main` around chat and stage) and drawers as labelled dialogs. The transcript is one stable `role="log"` container whose turns are articles named from stable fields. Two channels announce, so a reader hears progress without per-token chatter: a status region carries the composer activity line ([Den](den.md#composer-and-queue)), and the log announces each completed assistant turn once. Ticking relative times sit outside live regions so they never re-announce. Icon-only controls carry an `aria-label`; `aria-hidden` goes only on glyphs, never on text.

### Orca and AT-SPI

WebKitGTK exposes the document to AT-SPI when the accessibility bus is enabled, which Orca does. Roles, names and live attributes arrive as on macOS. WebKitGTK raises no event when a live region's content changes and Orca presents live regions only from that event, so on Linux a live-region bridge ([`live-region-bridge.ts`](../lycaon-den/src/platform/desktop/live-region-bridge.ts)) is the one announcement channel: it observes every ARIA live region under ARIA's ownership rules, has the shell speak changes as an ATK notification, and turns the region's own `aria-live` off so a later WebKitGTK cannot make Orca speak twice. [`live-region-inventory.json`](../lycaon-den/src/platform/desktop/live-region-inventory.json) and its test hold every region to a form the bridge can observe.

## WebKitGTK AT-SPI workaround

WebKitGTK aborts its web process while answering some AT-SPI text queries over certain content shapes, so a screen reader user loses the whole window. While the shell reports WebKitGTK, [`webkit-atspi-workaround.ts`](../lycaon-den/src/platform/desktop/webkit-atspi-workaround.ts) switches the affected sites to crash-safe alternatives that read the same; every other engine keeps its own rendering. [`webkit-atspi-workaround-inventory.json`](../lycaon-den/src/platform/desktop/webkit-atspi-workaround-inventory.json) lists each site and its test fails on an unlisted one. Shapes that are safe everywhere are enforced in source ([`list-item-accessibility-shape.test.ts`](../lycaon-den/src/platform/list-item-accessibility-shape.test.ts)), and `./task den:webkit:atspi` queries every text object on each supported WebKitGTK ([dev tasks](dev-tasks.md)).

## macOS Spoken Content (Speak selection / Speak under pointer)

Speak selection and VoiceOver read the selectable transcript; there is no in-app speech synthesis. User messages, assistant prose and code blocks must stay selectable. Chrome roots take the `data-den-chrome` mark through [`chromeProps()`](../lycaon-den/src/styling/ui-chrome.ts), which is `user-select: none`, so a stylesheet is one edit away from silencing the transcript. [`e2e/a11y-macos.spec.ts`](../lycaon-den/e2e/a11y-macos.spec.ts) checks the computed style in the running app, and `accessibility-macos-invariants.test.ts` refuses `none` on the prose body.

## Hover tips

A hover tip carries information the control does not already communicate: an unfamiliar action, a shortcut, a consequence, a disabled reason or hidden detail. Apply the choice to a whole control family. Tips are Den's own delegated, portaled layer ([`TooltipHost.tsx`](../lycaon-den/src/components/primitives/TooltipHost.tsx)), shown on hover or keyboard focus and on disabled controls. The native `title` attribute is banned ([`test/style-contracts/browser.ts`](../lycaon-den/src/test/style-contracts/browser.ts)): it ignores the theme, cannot be dismissed, varies under VoiceOver and never appears on a keyboard path. A tip is not an accessible name; an icon-only control keeps its own `aria-label`. Shortcut text in a tip comes from the registry ([`display-binding-for.ts`](../lycaon-den/src/shortcuts/display-binding-for.ts)).

## Focus + reduced motion baseline

Modals use one shared trap ([`modal-focus-trap.ts`](../lycaon-den/src/platform/interaction/modal-focus-trap.ts)) that supplies `aria-modal`, initial focus, Escape, focus restore and refcounted `inert`, so nested traps never clear an outer claim; `accessibility-macos-invariants.test.ts` fails a modal that bypasses it. Anchored popovers move and restore focus but leave the page interactive. Composite widgets (trees, gutters, trigger groups, tab lists) are one Tab stop with arrow-key roving from [`roving-focus.ts`](../lycaon-den/src/platform/interaction/roving-focus.ts) rather than a per-widget keydown loop. Returning to a retained stage never leaves focus on `body` or in an inert surface. Custom controls keep a visible `:focus-visible` ring. Keyboard bindings belong to [Keyboard shortcuts](keyboard-shortcuts.md).

Reduced motion follows `prefers-reduced-motion` on both platforms. It removes non-essential motion (smooth scrolling, height animation, splash and drawer transitions) while preserving meaning: disclosure keeps its reading anchor and content still arrives prepared. Motion for everyone else is unchanged. `focus-motion-a11y.test.ts` holds these rules.

## Manual verification checklist

Automated checks do not replace a screen reader on a device. The harness subset is [`e2e/a11y-macos.spec.ts`](../lycaon-den/e2e/a11y-macos.spec.ts), run through [`./task den:harness:test`](dev-tasks.md#den-harness-llm-drivable-stack); on device, verify live text rescaling at the largest size and minimum width, landmarks and one announcement per completed turn under VoiceOver or Orca, Speak selection on prose and code, reduced motion, and focus restore after dismissal.
