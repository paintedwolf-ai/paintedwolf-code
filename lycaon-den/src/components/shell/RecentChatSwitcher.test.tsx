import { flush } from "solid-js";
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
  setDispatcherContextForTests,
  setDispatcherPlatformForTests,
  setShortcutOverrides,
} from "../../shortcuts/dispatcher.ts";
import { NAV_LEADER_ID } from "../../shortcuts/keymap.ts";
import { seedStockFrame, stockBindingId } from "../../contributions/stock-frame-test.ts";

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
    flush(() => handle.step(1));
    expect(activeSessionId()).toBe("previous");
    expect(screen.getByTestId("recent-switcher").hasAttribute("aria-modal")).toBe(
      false,
    );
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
    flush(() => handle.step(1));
    releaseModifier();
    expect(onCommit).toHaveBeenCalledOnce();
    expect(onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
    expect(screen.queryByTestId("recent-switcher")).toBeNull();
  });

  // Cycling to the current chat is a no-op.
  it("does not navigate when it lands on the chat already in front", () => {
    const { handle, onCommit } = mount([entry("current"), entry("previous")]);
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
});

describe("RecentChatSwitcher shortcut dispatch", () => {
  afterEach(() => {
    resetDispatcherForTests();
  });

  function mountDispatched(overrides?: Record<string, string>) {
    setDispatcherPlatformForTests("macos");
    seedStockFrame();
    setDispatcherContextForTests(() => ({
      filesStageActive: false,
      overlayActive: false,
      composerFocused: false,
    }));
    if (overrides) setShortcutOverrides(overrides);
    const detach = attachDispatcher();
    const mounted = mount([entry("current"), entry("previous"), entry("older")]);
    const unreg = registerCommandHandler("session.recent", () => {
      mounted.handle.step(1);
    });
    return {
      ...mounted,
      cleanup: () => {
        unreg();
        detach();
        mounted.unmount();
      },
    };
  }

  it("commits on releasing the held opening modifier and ignores unrelated modifier release", () => {
    const ctx = mountDispatched();
    try {
      flush(() =>
        fireEvent.keyDown(window, { key: "Tab", code: "Tab", ctrlKey: true }),
      );
      expect(ctx.handle.isOpen()).toBe(true);
      expect(activeSessionId()).toBe("previous");

      // Unrelated Meta release must not commit a Ctrl-held gesture.
      flush(() => fireEvent.keyUp(window, { key: "Meta" }));
      expect(ctx.handle.isOpen()).toBe(true);
      expect(ctx.onCommit).not.toHaveBeenCalled();

      // Releasing the actual opening modifier commits.
      flush(() => fireEvent.keyUp(window, { key: "Control" }));
      expect(ctx.handle.isOpen()).toBe(false);
      expect(ctx.onCommit).toHaveBeenCalledOnce();
      expect(ctx.onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
    } finally {
      ctx.cleanup();
    }
  });

  it("commits on Enter after a remapped leader sequence and ignores unrelated keys or modifiers", () => {
    const ctx = mountDispatched({
      [NAV_LEADER_ID]: "Mod+;",
      [stockBindingId("session-recent")]: "Leader R",
    });
    try {
      // Arm leader (Mod+;), release Meta, then press R.
      flush(() =>
        fireEvent.keyDown(window, { key: ";", code: "Semicolon", metaKey: true }),
      );
      flush(() => fireEvent.keyUp(window, { key: "Meta" }));
      flush(() => fireEvent.keyDown(window, { key: "r", code: "KeyR" }));
      flush(() => fireEvent.keyUp(window, { key: "r", code: "KeyR" }));
      expect(ctx.handle.isOpen()).toBe(true);
      expect(activeSessionId()).toBe("previous");

      // Unrelated keys and stray modifier releases must not commit.
      flush(() => fireEvent.keyDown(window, { key: "x", code: "KeyX" }));
      flush(() => fireEvent.keyUp(window, { key: "Control" }));
      flush(() => fireEvent.keyUp(window, { key: "Meta" }));
      expect(ctx.handle.isOpen()).toBe(true);
      expect(ctx.onCommit).not.toHaveBeenCalled();

      // Explicit Enter commits the highlighted entry.
      flush(() => fireEvent.keyDown(window, { key: "Enter", code: "Enter" }));
      expect(ctx.handle.isOpen()).toBe(false);
      expect(ctx.onCommit).toHaveBeenCalledOnce();
      expect(ctx.onCommit.mock.calls[0]?.[0]?.sessionId).toBe("previous");
    } finally {
      ctx.cleanup();
    }
  });

  it("cancels on Escape and blur after a remapped leader sequence", () => {
    const ctx = mountDispatched({
      [NAV_LEADER_ID]: "Mod+;",
      [stockBindingId("session-recent")]: "Leader R",
    });
    try {
      flush(() =>
        fireEvent.keyDown(window, { key: ";", code: "Semicolon", metaKey: true }),
      );
      flush(() => fireEvent.keyUp(window, { key: "Meta" }));
      flush(() => fireEvent.keyDown(window, { key: "r", code: "KeyR" }));
      expect(ctx.handle.isOpen()).toBe(true);

      flush(() => fireEvent.keyDown(window, { key: "Escape", code: "Escape" }));
      expect(ctx.handle.isOpen()).toBe(false);
      expect(ctx.onCommit).not.toHaveBeenCalled();

      // Re-open via leader and cancel via blur.
      flush(() =>
        fireEvent.keyDown(window, { key: ";", code: "Semicolon", metaKey: true }),
      );
      flush(() => fireEvent.keyUp(window, { key: "Meta" }));
      flush(() => fireEvent.keyDown(window, { key: "r", code: "KeyR" }));
      expect(ctx.handle.isOpen()).toBe(true);

      flush(() => fireEvent.blur(window));
      expect(ctx.handle.isOpen()).toBe(false);
      expect(ctx.onCommit).not.toHaveBeenCalled();
    } finally {
      ctx.cleanup();
    }
  });
});
