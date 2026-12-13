# Den context, action menus, and reveal

Den has one accessible in-window menu primitive for both pointer context menus and explicit overflow controls. A menu is offered where it makes an action more discoverable, preserves a grounded source reference, or completes a local editing workflow. It never substitutes for a primary navigation control.

**See also:** [Den](den.md) · [Source navigation](source-navigation.md) · [In-view find](den.md#in-view-find) · [Keyboard shortcuts](keyboard-shortcuts.md)

**Machine truth:** contributed menu placements in [`platform/contributions/menus/`](../lycaon/config/packs/painted-wolf/platform/contributions/menus), generated into [`stock-frame.generated.ts`](../lycaon-den/src/contributions/stock-frame.generated.ts) by `./task codegen:contribution-inventory` · slot vocabulary in [`vocabulary.go`](../lycaon/internal/contribution/vocabulary.go) · built-in actions in [`context-action-catalog.ts`](../lycaon-den/src/components/context-action-catalog.ts) · the primitive [`ContextMenu.tsx`](../lycaon-den/src/components/ContextMenu.tsx) · Files menus in [`project-files-context-menu.ts`](../lycaon-den/src/files/commands/project-files-context-menu.ts) · guards in `lycaon-den/src/platform/context-menus-reveal-invariants.test.ts`

## Boundaries

Menus hold local actions, path transfer, and reveal. Opening a source in Den or an external editor is [source navigation](source-navigation.md); finding within a view is [in-view find](den.md#in-view-find). Reveal does not open an editor, opening does not reveal in the file manager, and in-view find does not become global search.

The native menu bar is the one menu not drawn by `ContextMenu.tsx`: the operating system draws it from `app_menu.*` contributions. Its rows are the same catalog commands with the same relevance, enablement, and resolved keymap, so an app-menu item and a context-menu item for one command cannot drift in availability.

## One primitive

`ContextMenu.tsx` is the sole in-window menu. Right-click, the keyboard context-menu key, and a visible overflow control all open it; the trigger chooses the interaction, never a second menu system. One primitive keeps focus, dismissal, submenus, and destructive placement identical everywhere.

An authored top level targets at most twelve rows in three groups, with related families moved into one submenu. This is a review target, not a runtime limit; dynamic inventories may exceed it.

Shared actions keep one order everywhere: Open, Reveal in tree, Open in, Copy path, Copy relative path, then Add to chat, with destructive actions last.

**A menu never replaces primary navigation.** A tab, navigation item, or overflow control may carry a menu only for actions the surface already provides. Surfaces with nothing local to offer (Home tiles, empty states, settings chrome, transcript prose without a live selection) grow no menu.

## Shared action ownership

The action catalog owns each built-in action's identity, label, destructive presentation, and keyboard binding. Command-backed actions resolve live label, enablement, and shortcut through the contribution registry; contributed actions and host-authored secret actions keep their own catalog owners but use the same dispatch boundary, which blocks disabled dispatch and reports failures. Domain helpers own composition for paths, copy variants, text editing, chat lifecycle, and windows. Surfaces supply facts and callbacks; they never redefine a shared label or fork launch behavior.

A menu acts on the same typed target as the surface's primary click. A fullscreen or source-open action resolves the same target as the inline card, and a pending or ambiguous host path keeps Open and Reveal in tree through the shared candidate chooser, never acquiring a guessed path for copy, attachment, or the file manager.

**Archive is one-way from the focused list.** Archiving puts a chat down; the way back is All chats, the only surface that can show an archived chat. Both lists use the same labels and relative order for shared actions.

Worker actions (Copy job ID, Open evidence, Add to chat for changed paths) live in worker detail, opened from the **Workers** tab.

### Open destinations

[`open-in-menu-items.ts`](../lycaon-den/src/components/open-in-menu-items.ts) provides one **Open in** submenu for every context and overflow menu, and explicit **Open in…** buttons use the same destination definitions. All path entry points resolve availability, preferences, and launch through [`open-local-path.ts`](../lycaon-den/src/platform/navigation/open-local-path.ts); navigation inside Den is [`open-source.ts`](../lycaon-den/src/platform/navigation/open-source.ts).

Files offer the file manager, configured editor, browser for formats in [`local-file-formats.json`](../lycaon-den/shared/local-file-formats.json), and default application, in that order; folders offer the file manager and editor. External opening uses the current file on disk, never a draft. Unavailable destinations stay visible and disabled with a reason; paths on another device omit them.

## Add to chat

Every attachment action uses one destination boundary. A chat surface adds to the chat it belongs to, declared once per surface; worker detail adds to the chat that dispatched the worker while its references keep citing the worker's own session. Project and global surfaces ask with **Choose a chat**, restricted to the item's project; the chooser stages an attachment and never sends. Raw tool output attaches only as a typed search hit on its tool call, never as copied text, and a diff attaches only once its path resolves to an attached root.

## Reveal in file manager

Reveal goes through one platform module and one native command; components never spawn `open -R`, `xdg-open`, or D-Bus calls themselves. On macOS it selects the item in Finder; on Linux it asks the desktop file manager over the freedesktop interface, then the portal, then the default handler. Den and the native command both check that the path is within the action's project roots. That check guards against accidental out-of-project actions; it is not an authorization boundary against a compromised renderer.

## Invariants

- One in-window menu primitive serves context and overflow menus.
- A menu never replaces a surface's primary navigation.
- Built-in actions have one catalog identity; surfaces never redefine shared labels.
- Menus act on the same typed target as the primary click.
- Archive is one-way from the focused list.
- OS reveal is spawned only from the platform module.
