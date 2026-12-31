import { createRoot, flush } from "solid-js";
import { render } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { NATIVE_UI_HANDLER_IDS } from "../contributions/native-ui-handlers.generated.ts";
import { createTranscriptKeyboard } from "../chat/transcript/presentation/transcript-keyboard.ts";
import { registerShellCommands } from "../components/shell/shell-commands.ts";
import { registerShellDismissCommand } from "../components/shell/shell-dismiss-command.ts";
import { bindFilesCommands } from "../files/commands/files-command-bindings.ts";
import { HelpMenuHost } from "../help/HelpMenuHost.tsx";
import { SEARCH_MODE_JUMP_COMMANDS } from "../search/crossbar-modes.ts";
import { resetDispatcherForTests } from "./dispatcher.ts";

const registered = vi.hoisted(() => new Set<string>());

vi.mock("./dispatcher.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./dispatcher.ts")>();
  return {
    ...actual,
    registerCommandHandler: (...args: Parameters<typeof actual.registerCommandHandler>) => {
      registered.add(args[0]);
      return actual.registerCommandHandler(...args);
    },
  };
});

// Handlers owned by component-local surfaces or keyboard matchers rather than top-level binders.
const COMPONENT_SCOPED_HANDLER_IDS: readonly string[] = [
  // Composer
  "composer.newline",
  "composer.recallNext",
  "composer.recallPrev",
  "composer.send",
  // CodeMirror editor host
  "editor.goToSymbol",
  "editor.nextChange",
  "editor.previousChange",
  // InlineEditPanel key matcher
  "editor.renameScopeEverywhere",
  "editor.renameScopeFile",
  // DiffsPage
  "files.diffNextFile",
  "files.diffPrevFile",
  "files.diffToggleCollapse",
  // ProjectLauncher / Crossbar list navigation
  "list.confirm",
  "list.down",
  "list.first",
  "list.last",
  "list.up",
  // Crossbar panel key matcher (handleCrossbarPanelKey)
  "search.escalate",
  "search.mode.next",
  "search.mode.prev",
  "search.toggleMatchCase",
  "search.toggleRegex",
  "search.toggleWholeWord",
  ...SEARCH_MODE_JUMP_COMMANDS.map((entry) => entry.commandId),
];

describe("native UI handler inventory coverage", () => {
  afterEach(() => {
    resetDispatcherForTests();
  });

  it("matches NATIVE_UI_HANDLER_IDS against handlers registered by real production binders", () => {
    let disposeRoot!: () => void;
    const mountedHelp = render(() => <HelpMenuHost />);
    try {
      createRoot((dispose) => {
        disposeRoot = dispose;
        registerShellCommands({
          stageColumnStageId: () => null,
        } as unknown as Parameters<typeof registerShellCommands>[0]);
        const releaseDismiss = registerShellDismissCommand(
          {} as unknown as Parameters<typeof registerShellDismissCommand>[0],
        );
        disposeRoot = () => {
          releaseDismiss();
          dispose();
        };
        bindFilesCommands({
          scope: {},
          tabs: {},
          documents: {},
          versions: {},
          restoration: {},
          editorActions: { abortEditorAction: () => {} },
        } as unknown as Parameters<typeof bindFilesCommands>[0]);
        createTranscriptKeyboard({
          active: () => true,
          rows: () => [],
          root: () => null,
          viewport: () => null,
          reveal: () => {},
          loadEarlier: async () => {},
          loadLater: async () => {},
          reportError: () => {},
        });
      });
      flush();

      const expectedAll = new Set(NATIVE_UI_HANDLER_IDS);
      const componentScoped = new Set(COMPONENT_SCOPED_HANDLER_IDS);

      // Every registered handler must belong to the generated inventory.
      for (const id of registered) {
        expect(expectedAll.has(id)).toBe(true);
      }

      // Every inventory id must be covered either by the top-level binders or the component-scoped set.
      const covered = new Set([...registered, ...componentScoped]);
      const missing = [...expectedAll].filter((id) => !covered.has(id)).sort();
      const extra = [...covered].filter((id) => !expectedAll.has(id)).sort();
      expect(missing).toEqual([]);
      expect(extra).toEqual([]);
      expect(registered.size).toBeGreaterThan(100);
    } finally {
      disposeRoot?.();
      mountedHelp.unmount();
    }
  });
});
