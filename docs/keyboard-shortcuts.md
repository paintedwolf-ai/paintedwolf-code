# Keyboard shortcuts

Keyboard shortcuts are one projection of the command catalog. The command defines behavior; a keybinding only says when a platform chord or leader sequence may invoke it.

**See also:** [Den](den.md) · [Search](search.md) · [Extend](extend.md#contribution-language) · [Accessibility](accessibility.md)

**Machine truth:** stock declarations under [`lycaon/config/packs/painted-wolf/platform/contributions/`](../lycaon/config/packs/painted-wolf/platform/contributions) (`commands/`, `keybindings/`, `menus/`), compiled by [`internal/contribution/compile.go`](../lycaon/internal/contribution/compile.go) · [`shortcuts/keymap.ts`](../lycaon-den/src/shortcuts/keymap.ts) (resolution and collision classes) · [`shortcuts/binding-policy.ts`](../lycaon-den/src/shortcuts/binding-policy.ts), [`shortcuts/platform.ts`](../lycaon-den/src/shortcuts/platform.ts) and [`shortcuts/reserved-chords.generated.ts`](../lycaon-den/src/shortcuts/reserved-chords.generated.ts) (refusals) · [`shortcuts/dispatcher.ts`](../lycaon-den/src/shortcuts/dispatcher.ts) (dispatch and sequences)

This page lists no chords. Extensions, conditions and user remapping change what is active, so the effective frame and **Settings → Keyboard shortcuts** are authoritative. UI copy that shows a chord asks the shortcut registry for the current display binding ([`display-binding-for.ts`](../lycaon-den/src/shortcuts/display-binding-for.ts)) and never hardcodes one.

## Command, placement, and binding

```text
command  = identity + title + relevance + enablement + typed action
menu     = command + placement
binding  = command + (platform chord | leader sequence) + dispatch scope
crossbar = command unless palette:false
```

Separating the command from its bindings prevents three drifts: a shortcut running different behavior from its menu item, help text describing a chord that is not bound, and client code inventing commands the host cannot validate.

A command needs at least one route (Crossbar, menu, keybinding or host-rendered panel), or compilation rejects it. Menu placement never hides a command from Crossbar; only `palette: false` does.

The host contribution frame validates references, collisions and conditions before Den installs a handler. Den routes an accepted chord to the command instead of embedding action logic in a global keydown switch, so every entry point shares the command's identity, conditions, input schema, authorization and result. Help, menus, Settings and Crossbar project the current frame. A relevant but disabled command stays visible in menus and Crossbar with the same host-derived reason, does not consume its chord, and returns the same structured rejection if state changes between display and invocation.

Availability is the conjunction of command relevance, enablement, placement, scope and binding conditions; a binding may narrow a command's conditions but never contradict them. Conditions are typed host and client facts (focused surface, active stage, selection, overlay state); dispatch never reads visible prose or DOM labels to infer intent.

Every consequential action also needs a visible, labeled route. A command reachable only by a chord is a design error.

## Dispatch scopes

Bindings declare where they compete: **Global** (navigation and commands safe from any surface), **Files** (tree, buffer, editor and review), **Composer**, and **Overlays** (the open modal, picker or command surface). The focused surface gets the first opportunity within its scope, and overlay bindings never leak to the page below. A command that may run while a text field has focus opts in with `allow_in_input`, so global dispatch never intercepts ordinary typing. A keydown an input method reports as composing never dispatches a command.

Escape is dismissal before it is a command. The layer that closes on an Escape press owns that press, so one press never closes a layer and falls through to the next ([`shell-dismiss-command.ts`](../lycaon-den/src/components/shell/shell-dismiss-command.ts)). Tab and arrow keys inside a widget belong to that widget's accessibility contract ([Accessibility](accessibility.md#focus--reduced-motion-baseline)), not to the command registry.

Each stock keybinding declares a default per platform, because modifier conventions and reserved chords differ. A platform whose menu bar owns a command and its chord is listed under `system_menu`, so the app never binds it there.

### Linux conventions

Linux has no global menu bar, so the title bar carries an **App menu** projecting the sections the macOS bar carries, opened from anywhere with `F10`. Window buttons and title-bar clicks follow the desktop's preferences from the Settings portal. `Mod` is Control and no stock default requires Super. Chords the desktop consumes are refused as `os` chords, so a Linux default that would land on one takes another spelling ([`linux-defaults.test.ts`](../lycaon-den/src/shortcuts/linux-defaults.test.ts)).

## Editing styles

The editing style (Standard, Emacs or Vim) defaults to Emacs on macOS, whose Control keys match its native text fields, and to Standard on Linux, where Control is the primary modifier. No style changes who owns the document: save, close, undo and redo run the same operations as the app commands. User overrides win over the style, and the style handles its keys before stock editor bindings. Editor operations are catalog commands, so Crossbar and customization reach them.

## Leader sequences

Modified chords are scarce, and the largest family competing for them (go to chat, to files, to each project context) is where a mnemonic matters most. A sequence spends one chord, the leader, to buy a namespace of bare keys.

A declaration spells its second step relative to the leader (`Leader C`), never as a literal prefix, because the leader is itself a rebindable entry (`nav.leader`). Rebinding it moves the whole namespace at once and rewrites sequence overrides that hung off the old leader. The dispatcher enforces:

- Only the leader opens a sequence, and only outside overlay scope, so an overlay keeps Escape and its own chords.
- The second step is a bare key. A modified key does not resolve.
- An armed leader owns the next key, which never reaches an editable control. Escape cancels; the leader again restarts.
- A pending leader expires and paints nothing while armed, so a sequence typed from memory never flashes UI. Sequences are discovered where every binding is: Crossbar, shortcut help and Settings.
- The leader cannot equal an active chord, a user binding cannot claim it, and a sequence override must start with the current leader.

## Refused bindings

A chord can be refused before any question of collision: it is unparseable, the platform's keyboard cannot produce it, or it is reserved. Reserved chords are of three kinds. **OS** chords are consumed by the window server or desktop before any app sees them. **System** chords are the platform's app conventions that its menu bar owns, which the app does receive. **Assistive** keys are the ones screen readers navigate with, reserved on every platform.

A stock default may sit on a system chord, because shipping the platform's own spelling of Close or Quit is correct. It may never sit on an OS chord or an assistive key: the press never arrives, so the binding would be dead and invisible in testing. A user binding may use none of the three. Settings refuses at capture and names the reason. Assistive keys are a guarantee, not a default the user can trade away: binding one takes away a screen-reader user's way out.

## Collisions

Resolution is deterministic: inactive conditions drop out, the focused scope wins, a user binding beats a default, and registration order never breaks a tie. Two stock keybindings claiming one chord in one scope on one platform fail compilation, because an equal-rank tie would deactivate both and ship a dead chord. Collisions with installed packs surface in Settings, where the person chooses or removes a binding; a conflict never runs both. An ordinary chord equal to the leader is reported separately as a leader shadow, because the leader wins by construction and the shadowed binding can never fire.

## Customization

Settings edits binding desired state, never command definitions; reset reveals the contributed default. An override is keyed by keybinding declaration id, not command id, because one command may carry several declarations and a rebind must retarget exactly one. Stored overrides are re-validated against the live frame and platform on every load, and one that fails is dropped: the frame, not the stored preference, decides what is live.

### Walk history

The walk rail is one Tab stop; arrow keys request the previous or next step. A pending comparison keeps focus and the playhead on the displayed step until the requested one settles. The position counter opens **Jump in walk**, whose Escape returns focus to the counter without closing the walk.
