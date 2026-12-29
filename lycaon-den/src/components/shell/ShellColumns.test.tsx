import { render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import { focusRegion, isFocusRegionMounted } from "../../shortcuts/focus-region.ts";
import { createAppStore } from "../../store/app-state.ts";
import { chatSessionKey, launchSurfaceKey } from "../../ui/resident-surfaces.ts";
import { ShellChatColumn, ShellStageColumn } from "./ShellColumns.tsx";
import type { HomeLaunchController } from "./home-launch-controller.ts";

const launchSeam = vi.hoisted(() => ({ props: null as null | { launchId: string; controller: unknown; onOpenProviders: () => void } }));
vi.mock("../home/LaunchConversation.tsx", () => ({
  LaunchConversation: (p: NonNullable<typeof launchSeam.props>) => {
    launchSeam.props = p;
    return <section aria-label="New chat" />;
  },
}));

it("forwards context entry to the mounted stage and releases the region when the column unmounts", () => {
  const [occupied, setOccupied] = createSignal(true);
  const idle = () => undefined;
  const view = render(() => (
    <ShellStageColumn
      occupied={occupied()}
      stageId="files"
      stack={{
        keys: () => [], presence: () => "idle", pending: () => null,
        displayed: () => null, prepared: () => false, generation: () => 0, markReady: idle, withdraw: idle,
      }}
      back={null}
      edges={{
        nav: { collapsed: false, automatic: false, side: "left", onExpand: idle },
        conversation: {
          collapsed: false, side: "right", onExpand: idle, hiddenWhenNarrow: false,
          onWiden: idle, widenRefusals: () => 0,
        },
      }}
      windowEdges={[]}
      appStore={createAppStore()}
      sessionTabs={{ sessionId: () => null, openTab: () => null, selectTab: idle, showConversation: idle }}
      workers={{ selectedWorkerId: () => null, openWorkers: idle, worklogOpen: () => false, openWorklog: idle }}
      notifications={<><button>Other stage control</button><input class="cm-content" aria-label="Editor" /></>}
      waitingVisible={false}
      preparation={undefined}
      onReady={idle}
    >
      {() => null}
    </ShellStageColumn>
  ));

  const editor = screen.getByRole("textbox", { name: "Editor" });
  const column = screen.getByRole("main", { name: "Stage" }).parentElement!;
  column.focus();
  expect(document.activeElement).toBe(column);
  screen.getByRole("button", { name: "Other stage control" }).focus();
  expect(focusRegion("context")).toBe(true);
  expect(document.activeElement).toBe(editor);

  flush(() => setOccupied(false));
  expect(isFocusRegionMounted("context")).toBe(false);
  expect(focusRegion("context")).toBe(false);
  flush(() => setOccupied(true));
  expect(focusRegion("context")).toBe(true);
  const remountedEditor = screen.getByRole("textbox", { name: "Editor" });
  expect(remountedEditor).not.toBe(editor);
  expect(document.activeElement).toBe(remountedEditor);

  view.unmount();
  expect(focusRegion("context")).toBe(false);
});

it("renders a foreground launch as a resident conversation surface", () => {
  const idle = () => undefined;
  const key = launchSurfaceKey("launch-1");
  const homeLaunch = {} as HomeLaunchController;
  const onOpenProviders = vi.fn();
  render(() => (
    <ShellChatColumn
      stack={{
        keys: () => [key], presence: () => "active", pending: () => null,
        displayed: () => key, prepared: () => true, generation: () => 0, markReady: idle, withdraw: idle,
      }}
      sourceBack={null}
      stageOpening={false}
      preparation={() => ({ pending: () => [] }) as never}
      homeLaunch={homeLaunch}
      onOpenProviders={onOpenProviders}
    >
      {() => null}
    </ShellChatColumn>
  ));
  const surface = document.querySelector(`[data-resident-key="${key}"]`);
  expect(surface?.querySelector('section[aria-label="New chat"]')).not.toBeNull();
  expect(launchSeam.props?.launchId).toBe("launch-1");
  expect(launchSeam.props?.controller).toBe(homeLaunch);
  launchSeam.props?.onOpenProviders();
  expect(onOpenProviders).toHaveBeenCalledOnce();
});

afterEach(() => {
  vi.useRealTimers();
});

it("holds resident chat surface preparing through paint until chatPayloadAvailable becomes true", () => {
  vi.useFakeTimers();
  const idle = () => undefined;
  const key = chatSessionKey("p1", "s1");
  const [available, setAvailable] = createSignal(false);
  const chatPayloadAvailable = vi.fn(() => available());
  const onReady = vi.fn();
  render(() => (
    <ShellChatColumn
      stack={{
        keys: () => [key], presence: () => "pending", pending: () => key,
        displayed: () => null, prepared: () => false, generation: () => 0, markReady: onReady, withdraw: idle,
      }}
      sourceBack={null}
      stageOpening={false}
      preparation={() => ({ register: () => idle, pending: () => [] }) as never}
      chatPayloadAvailable={chatPayloadAvailable}
      homeLaunch={{} as HomeLaunchController}
      onOpenProviders={idle}
    >
      {() => <div data-testid="chat-body" />}
    </ShellChatColumn>
  ));
  expect(chatPayloadAvailable).toHaveBeenCalledWith({ projectId: "p1", sessionId: "s1" });
  const surface = document.querySelector(`[data-resident-key="${key}"]`);
  expect(surface?.getAttribute("data-presentation")).toBe("preparing");

  vi.advanceTimersByTime(500);
  flush();
  expect(surface?.getAttribute("data-presentation")).toBe("preparing");
  expect(onReady).not.toHaveBeenCalled();

  flush(() => setAvailable(true));
  expect(surface?.getAttribute("data-presentation")).toBe("preparing");
  expect(onReady).not.toHaveBeenCalled();

  vi.advanceTimersByTime(300);
  flush();
  expect(surface?.getAttribute("data-presentation")).toBe("published");
  expect(onReady).toHaveBeenCalledExactlyOnceWith(key, 0);
});

it("does not publish a resident chat surface if payload withdraws before paint completes", () => {
  vi.useFakeTimers();
  const idle = () => undefined;
  const key = chatSessionKey("p1", "s2");
  const [available, setAvailable] = createSignal(false);
  const onReady = vi.fn();
  render(() => (
    <ShellChatColumn
      stack={{
        keys: () => [key], presence: () => "pending", pending: () => key,
        displayed: () => null, prepared: () => false, generation: () => 0, markReady: onReady, withdraw: idle,
      }}
      sourceBack={null}
      stageOpening={false}
      preparation={() => ({ register: () => idle, pending: () => [] }) as never}
      chatPayloadAvailable={() => available()}
      homeLaunch={{} as HomeLaunchController}
      onOpenProviders={idle}
    >
      {() => <div data-testid="chat-body" />}
    </ShellChatColumn>
  ));

  flush(() => setAvailable(true));
  flush(() => setAvailable(false));
  vi.advanceTimersByTime(500);
  flush();

  const surface = document.querySelector(`[data-resident-key="${key}"]`);
  expect(surface?.getAttribute("data-presentation")).toBe("preparing");
  expect(onReady).not.toHaveBeenCalled();
});
