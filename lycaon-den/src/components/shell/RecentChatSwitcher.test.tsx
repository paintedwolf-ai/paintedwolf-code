import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { MruEntry } from "../../chat/session/mru-switcher-model.ts";
import {
  RecentChatSwitcher,
  type RecentChatSwitcherHandle,
} from "./RecentChatSwitcher.tsx";
import {
  attachDispatcher,
  registerCommandHandler,
  resetDispatcherForTests,
  setAskSendArmed,
  setComposerFocused,
  setDispatcherPlatformForTests,
  setShortcutOverrides,
} from "../../shortcuts/dispatcher.ts";
import {
  seedStockFrame,
  stockBindingId,
  stockId,
} from "../../contributions/stock-frame-test.ts";
import { resetContributionStoreForTest } from "../../contributions/contribution-store.ts";
import {
  activateAppMenuCommand,
  attachAppMenuCommands,
  resetAppMenuForTests,
} from "../../platform/desktop/app-menu.ts";

function entry(sessionId: string, projectId = "p1"): MruEntry {
  return { projectId, sessionId, title: sessionId, projectName: projectId };
}

function mount(entries: MruEntry[], onCommit = vi.fn()) {
  let handle: RecentChatSwitcherHandle | undefined;
  const rendered = render(() => (
    <RecentChatSwitcher
      ref={(h) => (handle = h)}
      entries={entries}
      onCommit={onCommit}
    />
  ));
  return { handle: handle!, onCommit, ...rendered };
}

function activeSessionId(): string | undefined {
  return screen
    .getAllByTestId("recent-switcher-row")
    .find((el) => el.getAttribute("data-active") === "true")
    ?.getAttribute("data-session-id") ?? undefined;
}

function holdModifier(): void {
  flush(() => fireEvent.keyDown(window, { key: "Control", ctrlKey: true }));
}

function releaseModifier(): void {
  flush(() => fireEvent.keyUp(window, { key: "Control" }));
}

describe("RecentChatSwitcher", () => {
  it("stays hidden until the gesture starts", () => {
    mount([entry("a"), entry("b")]);
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
  });

  // The first step selects the previous chat.
  it("opens on the previous chat", () => {
    const { handle } = mount([entry("current"), entry("previous"), entry("older")]);
    holdModifier();
    flush(() => handle.step(1));
    expect(activeSessionId()).toBe("previous");
    expect(screen.getByTestId("recent-switcher").hasAttribute("aria-modal")).toBe(
      false,
    );
    releaseModifier();
  });

  it("steps further while the modifier is held", () => {
    const { handle } = mount([entry("current"), entry("previous"), entry("older")]);
    flush(() => handle.step(1));
    expect(screen.getByTestId("recent-switcher-status").textContent).toBe(
      "Recent chat 2 of 3: previous",
    );
    flush(() => handle.step(1));
    expect(activeSessionId()).toBe("older");
    expect(screen.getByTestId("recent-switcher-status").textContent).toBe(
      "Recent chat 3 of 3: older",
    );
  });

  it("wraps around the list", () => {
    const { handle } = mount([entry("current"), entry("previous")]);
    flush(() => handle.step(1));
    flush(() => handle.step(1));
    expect(activeSessionId()).toBe("current");
  });

  it("opens on the oldest chat when stepping backward", () => {
    const { handle } = mount([entry("current"), entry("previous"), entry("older")]);
    flush(() => handle.step(-1));
    expect(activeSessionId()).toBe("older");
  });

  it("commits the selected chat when the modifier is released", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous")]);
    holdModifier();
    flush(() => handle.step(1));
    releaseModifier();
    expect(onCommit).toHaveBeenCalledOnce();
    expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
  });

  // Cycling to the current chat is a no-op.
  it("does not navigate when it lands on the chat already in front", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous")]);
    holdModifier();
    flush(() => handle.step(1));
    flush(() => handle.step(1));
    releaseModifier();
    expect(onCommit).not.toHaveBeenCalled();
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
  });

  // The shell routes dismissal through the handle.
  it("cancels without navigating", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous")]);
    flush(() => handle.step(1));
    expect(handle.isOpen()).toBe(true);
    flush(handle.cancel);
    expect(handle.isOpen()).toBe(false);
    expect(onCommit).not.toHaveBeenCalled();
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
  });

  // Blur cancels the open gesture.
  it("closes when the window loses focus mid-gesture", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous")]);
    flush(() => handle.step(1));
    flush(() => fireEvent.blur(window));
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
    expect(onCommit).not.toHaveBeenCalled();
  });

  it("commits the clicked chat without requiring a preceding mouse-enter event", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous"), entry("older")]);
    flush(() => handle.step(1));
    const rows = screen.getAllByTestId("recent-switcher-row");
    fireEvent.click(rows[2]!);
    expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("older");
  });

  it("does nothing with no chats to switch between", () => {
    const { handle } = mount([]);
    flush(() => handle.step(1));
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
  });

  it("names the project each chat belongs to", () => {
    const { handle } = mount([entry("a", "p1"), entry("b", "p2")]);
    flush(() => handle.step(1));
    expect(screen.getByTestId("recent-switcher").textContent).toContain("p2");
  });

  it("ignores a later Control press and closes on Enter when opened without a held modifier", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous"), entry("older")]);
    flush(() => handle.step(1));
    expect(screen.getByTestId("recent-switcher")).toBeTruthy();

    // A later press and release of Control must not switch chats.
    holdModifier();
    releaseModifier();
    expect(onCommit).not.toHaveBeenCalled();
    expect(screen.getByTestId("recent-switcher")).toBeTruthy();

    // Arrow keys move the selection and Enter commits the chosen chat.
    flush(() => fireEvent.keyDown(window, { key: "ArrowDown" }));
    expect(activeSessionId()).toBe("older");
    flush(() => fireEvent.keyDown(window, { key: "Enter" }));
    expect(onCommit).toHaveBeenCalledOnce();
    expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("older");
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
  });

  it("closes on Escape or backdrop click without committing when opened without a held modifier", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous")]);
    flush(() => handle.step(1));
    flush(() => fireEvent.keyDown(window, { key: "Escape" }));
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
    expect(onCommit).not.toHaveBeenCalled();

    flush(() => handle.step(1));
    flush(() => fireEvent.click(screen.getByTestId("recent-switcher-backdrop")));
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
    expect(onCommit).not.toHaveBeenCalled();
  });

  it("ignores a freshly pressed Meta key while already open in hold-to-cycle mode", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous")]);
    holdModifier();
    flush(() => handle.step(1));
    flush(() => fireEvent.keyDown(window, { key: "Meta", metaKey: true }));
    flush(() => fireEvent.keyUp(window, { key: "Meta" }));
    expect(onCommit).not.toHaveBeenCalled();
    expect(screen.getByTestId("recent-switcher")).toBeTruthy();
    releaseModifier();
    expect(onCommit).toHaveBeenCalledOnce();
  });

  describe("dispatcher and app-menu integration", () => {
    afterEach(() => {
      resetAppMenuForTests();
      resetDispatcherForTests();
      resetContributionStoreForTest();
    });

    it("takes focus and overlay scope when opened via two-key shortcut from a focused composer draft", async () => {
      seedStockFrame();
      setDispatcherPlatformForTests("macos");
      const detach = attachDispatcher();
      const composerSend = vi.fn();
      const composerRecallPrev = vi.fn();
      const composerRecallNext = vi.fn();
      const outerDismiss = vi.fn();
      registerCommandHandler("composer.send", composerSend);
      registerCommandHandler("composer.recallPrev", composerRecallPrev);
      registerCommandHandler("composer.recallNext", composerRecallNext);
      registerCommandHandler("overlay.dismiss", outerDismiss);

      const { handle, onCommit } = mount([entry("current"), entry("previous"), entry("older")]);
      registerCommandHandler("session.recent", () => handle.step(1));
      setShortcutOverrides({ [stockBindingId("session-recent")]: "Mod+; R" });

      const textarea = document.createElement("textarea");
      textarea.value = "unfinished draft";
      document.body.appendChild(textarea);
      textarea.focus();
      const focusClaim = {};
      setComposerFocused(true, focusClaim);

      try {
        // Open via two-key sequence (leader released before second key).
        flush(() => fireEvent.keyDown(textarea, { key: ";", code: "Semicolon", metaKey: true }));
        flush(() => fireEvent.keyUp(window, { key: "Meta" }));
        flush(() => fireEvent.keyDown(textarea, { key: "r", code: "KeyR" }));
        await Promise.resolve();

        expect(screen.getByTestId("recent-switcher")).toBeTruthy();
        expect(document.activeElement).toBe(screen.getByTestId("recent-switcher"));

        // Arrow keys move only the switcher list, not composer history.
        flush(() => fireEvent.keyDown(document.activeElement!, { key: "ArrowUp", code: "ArrowUp" }));
        expect(composerRecallPrev).not.toHaveBeenCalled();
        expect(activeSessionId()).toBe("current");
        flush(() => fireEvent.keyDown(document.activeElement!, { key: "ArrowDown", code: "ArrowDown" }));
        expect(composerRecallNext).not.toHaveBeenCalled();
        expect(activeSessionId()).toBe("previous");

        // Escape closes only the switcher and restores focus to the composer.
        flush(() => fireEvent.keyDown(document.activeElement!, { key: "Escape", code: "Escape" }));
        expect(screen.queryByTestId("recent-switcher")).toBeNull();
        expect(outerDismiss).not.toHaveBeenCalled();
        expect(onCommit).not.toHaveBeenCalled();
        expect(document.activeElement).toBe(textarea);

        // Open again and press Enter: opens the chat once and sends nothing.
        flush(() => fireEvent.keyDown(textarea, { key: ";", code: "Semicolon", metaKey: true }));
        flush(() => fireEvent.keyUp(window, { key: "Meta" }));
        flush(() => fireEvent.keyDown(textarea, { key: "r", code: "KeyR" }));
        await Promise.resolve();

        flush(() => fireEvent.keyDown(document.activeElement!, { key: "Enter", code: "Enter" }));
        expect(onCommit).toHaveBeenCalledOnce();
        expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
        expect(composerSend).not.toHaveBeenCalled();
        expect(textarea.value).toBe("unfinished draft");
      } finally {
        setComposerFocused(false, focusClaim);
        textarea.remove();
        detach();
      }
    });

    it("keeps an armed ask-dock choice from submitting when opened via two-key shortcut", async () => {
      seedStockFrame();
      setDispatcherPlatformForTests("macos");
      const detach = attachDispatcher();
      const askSend = vi.fn();
      const outerDismiss = vi.fn();
      registerCommandHandler("composer.send", vi.fn());
      registerCommandHandler("overlay.dismiss", outerDismiss);

      const { handle, onCommit } = mount([entry("current"), entry("previous"), entry("older")]);
      registerCommandHandler("session.recent", () => handle.step(1));
      setShortcutOverrides({ [stockBindingId("session-recent")]: "Mod+; R" });

      const dock = document.createElement("div");
      const radio = document.createElement("input");
      radio.type = "radio";
      radio.checked = true;
      dock.appendChild(radio);
      document.body.appendChild(dock);
      radio.focus();
      const askClaim = {};
      setAskSendArmed(true, askClaim, (target) => target === radio, askSend);

      try {
        // Open via two-key sequence from the armed ask choice.
        flush(() => fireEvent.keyDown(radio, { key: ";", code: "Semicolon", metaKey: true }));
        flush(() => fireEvent.keyUp(window, { key: "Meta" }));
        flush(() => fireEvent.keyDown(radio, { key: "r", code: "KeyR" }));
        await Promise.resolve();

        expect(document.activeElement).toBe(screen.getByTestId("recent-switcher"));

        // Arrow moves only the list; Escape closes only the switcher.
        flush(() => fireEvent.keyDown(document.activeElement!, { key: "ArrowDown", code: "ArrowDown" }));
        expect(activeSessionId()).toBe("older");
        flush(() => fireEvent.keyDown(document.activeElement!, { key: "Escape", code: "Escape" }));
        expect(screen.queryByTestId("recent-switcher")).toBeNull();
        expect(outerDismiss).not.toHaveBeenCalled();
        expect(askSend).not.toHaveBeenCalled();
        expect(document.activeElement).toBe(radio);

        // Open again and press Enter: opens the chat once and does not submit the ask answer.
        flush(() => fireEvent.keyDown(radio, { key: ";", code: "Semicolon", metaKey: true }));
        flush(() => fireEvent.keyUp(window, { key: "Meta" }));
        flush(() => fireEvent.keyDown(radio, { key: "r", code: "KeyR" }));
        await Promise.resolve();

        flush(() => fireEvent.keyDown(document.activeElement!, { key: "Enter", code: "Enter" }));
        expect(onCommit).toHaveBeenCalledOnce();
        expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
        expect(askSend).not.toHaveBeenCalled();
      } finally {
        setAskSendArmed(false, askClaim);
        dock.remove();
        detach();
      }
    });

    it("detects held Control across activateAppMenuCommand and stays open on a bare menu click", () => {
      seedStockFrame();
      const { handle, onCommit } = mount([entry("current"), entry("previous"), entry("older")]);
      const detachMenu = attachAppMenuCommands((commandId) => {
        if (commandId === stockId("session-recent")) handle.step(1);
      });

      try {
        // Native accelerator with Control held down: releasing Control opens the chat.
        flush(() => fireEvent.keyDown(window, { key: "Control", ctrlKey: true }));
        flush(() => {
          expect(activateAppMenuCommand(stockId("session-recent"))).toBe(true);
        });
        expect(screen.getByTestId("recent-switcher").hasAttribute("aria-modal")).toBe(false);
        releaseModifier();
        expect(onCommit).toHaveBeenCalledOnce();
        expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
        expect(screen.queryByTestId("recent-switcher")).toBeNull();

        // Menu click with no key held: opens in clear-choice modal mode, ignores a later Control press, closes on Enter.
        flush(() => {
          expect(activateAppMenuCommand(stockId("session-recent"))).toBe(true);
        });
        expect(screen.getByTestId("recent-switcher").getAttribute("aria-modal")).toBe("true");
        flush(() => fireEvent.keyDown(window, { key: "Control", ctrlKey: true }));
        releaseModifier();
        expect(onCommit).toHaveBeenCalledTimes(1);
        expect(screen.getByTestId("recent-switcher")).toBeTruthy();

        flush(() => fireEvent.keyDown(window, { key: "Enter", code: "Enter" }));
        expect(onCommit).toHaveBeenCalledTimes(2);
        expect(screen.queryByTestId("recent-switcher")).toBeNull();
      } finally {
        detachMenu();
      }
    });

    it("commits only when releasing a modifier that was held at open", () => {
      const { handle, onCommit } = mount([entry("current"), entry("previous")]);
      holdModifier();
      flush(() => handle.step(1));
      expect(handle.isOpen()).toBe(true);

      // Releasing an unrelated modifier must not commit or close.
      flush(() => fireEvent.keyUp(window, { key: "Meta" }));
      expect(onCommit).not.toHaveBeenCalled();
      expect(handle.isOpen()).toBe(true);

      // Releasing the opening Control modifier commits.
      releaseModifier();
      expect(onCommit).toHaveBeenCalledOnce();
      expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
      expect(handle.isOpen()).toBe(false);
    });

    it("closes and relinquishes gestures when entries become empty while open", () => {
      const [entries, setEntries] = createSignal<MruEntry[]>([entry("current"), entry("previous")]);
      let handle: RecentChatSwitcherHandle | undefined;
      const onCommit = vi.fn();
      render(() => (
        <RecentChatSwitcher
          ref={(h) => (handle = h)}
          entries={entries()}
          onCommit={onCommit}
        />
      ));

      flush(() => handle!.step(1));
      expect(handle!.isOpen()).toBe(true);

      flush(() => setEntries([]));
      expect(handle!.isOpen()).toBe(false);
      expect(screen.queryByTestId("recent-switcher")).toBeNull();

      // Enter is no longer intercepted once the invisible switcher closes.
      const enter = new KeyboardEvent("keydown", { key: "Enter", cancelable: true });
      window.dispatchEvent(enter);
      expect(enter.defaultPrevented).toBe(false);
      expect(onCommit).not.toHaveBeenCalled();
    });
  });
});
