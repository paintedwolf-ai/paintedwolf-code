import { describe, expect, it } from "vitest";
import {
  e2eChord,
  e2eNavLeader,
  e2eShortcutPlatform,
  playwrightPressForChord,
} from "../../e2e/shortcuts.ts";
import { bindingToKeyboardEventInits, displayBinding } from "./chord.ts";
import { DEFAULT_NAV_LEADER_CHORDS } from "./keymap.ts";
import { frameKeymapSource } from "../contributions/frame-keymap.ts";
import { STOCK_FRAME } from "../contributions/stock-frame.generated.ts";
import { stockBindingId } from "../contributions/stock-frame-test.ts";

describe("e2e shortcut helper", () => {
  it.each([
    {
      nodePlatform: "darwin" as const,
      tauriPlatform: "macos" as const,
      expectedLeaderPress: "Meta+;",
      expectedLeaderDisplay: "⌘;",
      expectedSearchPress: "Meta+k",
      expectedSearchDisplay: "⌘K",
      expectedLauncherPress: "Meta+p",
      expectedLauncherDisplay: "⌘P",
    },
    {
      nodePlatform: "linux" as const,
      tauriPlatform: "linux" as const,
      expectedLeaderPress: "Control+Shift+;",
      expectedLeaderDisplay: "Ctrl+Shift+;",
      expectedSearchPress: "Control+k",
      expectedSearchDisplay: "Ctrl+K",
      expectedLauncherPress: "Control+p",
      expectedLauncherDisplay: "Ctrl+P",
    },
    {
      nodePlatform: "win32" as const,
      tauriPlatform: "windows" as const,
      expectedLeaderPress: "Control+;",
      expectedLeaderDisplay: "Ctrl+;",
      expectedSearchPress: "Control+k",
      expectedSearchDisplay: "Ctrl+K",
      expectedLauncherPress: "Control+p",
      expectedLauncherDisplay: "Ctrl+P",
    },
  ])(
    "matches declared keymap bindings for $nodePlatform ($tauriPlatform)",
    ({
      nodePlatform,
      tauriPlatform,
      expectedLeaderPress,
      expectedLeaderDisplay,
      expectedSearchPress,
      expectedSearchDisplay,
      expectedLauncherPress,
      expectedLauncherDisplay,
    }) => {
      expect(e2eShortcutPlatform(nodePlatform)).toBe(tauriPlatform);
      expect(e2eShortcutPlatform(tauriPlatform)).toBe(tauriPlatform);

      const source = frameKeymapSource(STOCK_FRAME, tauriPlatform);
      const leader = e2eNavLeader(nodePlatform);
      expect(leader).toEqual({
        canonical: DEFAULT_NAV_LEADER_CHORDS[tauriPlatform],
        press: expectedLeaderPress,
        display: expectedLeaderDisplay,
      });
      expect(leader.canonical).toBe(source.defaultLeaderChord);
      expect(leader.display).toBe(displayBinding(source.defaultLeaderChord, tauriPlatform));

      const searchDecl = source.declarations.find((d) => d.id === stockBindingId("search-open"));
      const launcherDecl = source.declarations.find((d) => d.id === stockBindingId("launcher-open"));
      expect(searchDecl?.defaults[0]).toBe("Mod+K");
      expect(launcherDecl?.defaults[0]).toBe("Mod+P");

      expect(e2eChord(searchDecl!.defaults[0]!, nodePlatform)).toEqual({
        canonical: "Mod+K",
        press: expectedSearchPress,
        display: expectedSearchDisplay,
      });
      expect(e2eChord(launcherDecl!.defaults[0]!, nodePlatform)).toEqual({
        canonical: "Mod+P",
        press: expectedLauncherPress,
        display: expectedLauncherDisplay,
      });
    },
  );

  it("handles explicit modifiers and rejects invalid chords or unsupported platforms", () => {
    expect(playwrightPressForChord("Ctrl+Alt+Shift+Super+Enter", "linux")).toBe(
      "Control+Alt+Shift+Meta+Enter",
    );
    expect(() => e2eShortcutPlatform("freebsd")).toThrow(
      /Unsupported E2E shortcut platform/,
    );
    expect(() => playwrightPressForChord("NotAKey", "macos")).toThrow(
      /Invalid canonical chord/,
    );
  });
});

describe("bindingToKeyboardEventInits", () => {
  it("converts single chords, sequences, and rejects invalid bindings", () => {
    expect(bindingToKeyboardEventInits("NotAKey", "macos")).toBeNull();
    expect(bindingToKeyboardEventInits("Mod+K NotAKey", "macos")).toBeNull();
    expect(bindingToKeyboardEventInits("Mod+K", "macos")).toEqual([
      { key: "k", code: "KeyK", metaKey: true, ctrlKey: false, altKey: false, shiftKey: false },
    ]);
    expect(bindingToKeyboardEventInits("?", "windows")).toEqual([
      { key: "?", code: "Slash", metaKey: false, ctrlKey: false, altKey: false, shiftKey: true },
    ]);
    expect(bindingToKeyboardEventInits("Mod+Shift+; C", "linux")).toEqual([
      { key: ";", code: "Semicolon", metaKey: false, ctrlKey: true, altKey: false, shiftKey: true },
      { key: "c", code: "KeyC", metaKey: false, ctrlKey: false, altKey: false, shiftKey: false },
    ]);
  });
});
