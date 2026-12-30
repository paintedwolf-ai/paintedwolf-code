// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { createRoot, createSignal, flush } from "solid-js";
import { createTranscriptKeyboard, lastTranscriptRow } from "./transcript-keyboard.ts";
import { invokeCommand, resetDispatcherForTests } from "../../../shortcuts/dispatcher.ts";

let dispose: (() => void) | undefined;
afterEach(() => { dispose?.(); resetDispatcherForTests(); vi.unstubAllGlobals(); document.body.replaceChildren(); });

it("finds the last message row by transcript index, not the first DOM match", () => {
  const root = document.createElement("div");
  root.innerHTML = `
    <div class="transcript-viewport-row" data-index="4" data-msg-id="e"></div>
    <div class="transcript-viewport-row" data-index="2" data-msg-id="c"></div>
    <div class="transcript-viewport-row" data-index="5" data-time-row="t"></div>
    <div class="transcript-viewport-row" data-index="3" data-msg-id="d"></div>`;
  expect(lastTranscriptRow(root)?.dataset.msgId).toBe("e");
  expect(lastTranscriptRow(document.createElement("div"))).toBeNull();
});

it("reveals logical messages and does not reclaim focus after the user leaves", async () => {
  const frames: FrameRequestCallback[] = [];
  vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) => { frames.push(callback); return frames.length; });
  vi.stubGlobal("cancelAnimationFrame", vi.fn());
  const viewport = document.createElement("div"); viewport.tabIndex = -1;
  const input = document.createElement("input");
  document.body.append(viewport, input);
  const reveal = vi.fn();
  createRoot(stop => {
    dispose = stop;
    createTranscriptKeyboard({ active: () => true, rows: () => [{ key: "a", kind: "user" }, { key: "time", kind: "time" }, { key: "b", kind: "assistant" }],
      root: () => viewport, viewport: () => viewport, reveal, loadEarlier: async () => {}, loadLater: async () => {}, reportError: error => { throw error; } });
  });
  flush();
  viewport.focus();
  invokeCommand("chat.nextMessage");
  expect(reveal).toHaveBeenLastCalledWith(0);
  const row = document.createElement("div"); row.tabIndex = -1; row.className = "transcript-viewport-row"; row.dataset.msgId = "a";
  viewport.append(row);
  frames.shift()!(0);
  expect(document.activeElement).toBe(row);
  invokeCommand("chat.nextMessage");
  expect(reveal).toHaveBeenLastCalledWith(2);
  input.focus();
  const second = row.cloneNode() as HTMLElement; second.dataset.msgId = "b"; viewport.append(second);
  frames.shift()!(0);
  expect(document.activeElement).toBe(input);
});

it("loads older messages before choosing the previous row", async () => {
  const reveal = vi.fn();
  vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1));
  vi.stubGlobal("cancelAnimationFrame", vi.fn());
  const viewport = document.createElement("div"); viewport.tabIndex = -1; document.body.append(viewport);
  const row = document.createElement("div"); row.tabIndex = -1; row.dataset.msgId = "new"; viewport.append(row);
  const [rows, setRows] = createSignal([{ key: "new", kind: "user" }]);
  const load = vi.fn(async () => { setRows([{ key: "old", kind: "assistant" }, ...rows()]); });
  createRoot(stop => {
    dispose = stop;
    createTranscriptKeyboard({ active: () => true, rows, root: () => viewport, viewport: () => viewport, reveal,
      loadEarlier: load, loadLater: async () => {}, reportError: error => { throw error; } });
  });
  flush();
  row.focus();
  invokeCommand("chat.previousMessage");
  await Promise.resolve();
  expect(load).toHaveBeenCalledWith(false);
  expect(reveal).toHaveBeenCalledWith(0);
});

it("loads the history leading to the live tail before choosing the next row", async () => {
  const reveal = vi.fn();
  vi.stubGlobal("requestAnimationFrame", vi.fn(() => 1));
  vi.stubGlobal("cancelAnimationFrame", vi.fn());
  const viewport = document.createElement("div"); viewport.tabIndex = -1; document.body.append(viewport);
  const row = document.createElement("div"); row.tabIndex = -1; row.dataset.msgId = "old"; viewport.append(row);
  const [rows, setRows] = createSignal([{ key: "old", kind: "user" }]);
  const later = vi.fn(async () => { setRows([...rows(), { key: "newer", kind: "assistant" }]); });
  createRoot(stop => {
    dispose = stop;
    createTranscriptKeyboard({ active: () => true, rows, root: () => viewport, viewport: () => viewport, reveal,
      loadEarlier: async () => {}, loadLater: later, reportError: error => { throw error; } });
  });
  flush();
  row.focus();
  invokeCommand("chat.nextMessage");
  await Promise.resolve();
  expect(later).toHaveBeenCalledWith(false);
  expect(reveal).toHaveBeenCalledWith(1);
});

function mountedMessages() {
  const frames: FrameRequestCallback[] = [];
  vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) => { frames.push(callback); return frames.length; });
  vi.stubGlobal("cancelAnimationFrame", vi.fn());
  const viewport = document.createElement("div");
  viewport.tabIndex = -1;
  const message = (key: string) => {
    const row = document.createElement("div");
    row.className = "transcript-viewport-row";
    row.dataset.msgId = key;
    viewport.append(row);
    return row;
  };
  const rows = [message("first"), message("last")] as const;
  document.body.append(viewport);
  const reveal = vi.fn();
  const [active, setActive] = createSignal(true);
  createRoot(stop => {
    dispose = stop;
    const keyboard = createTranscriptKeyboard({ active,
      rows: () => [{ key: "first", kind: "user" }, { key: "last", kind: "assistant" }],
      root: () => viewport, viewport: () => viewport, reveal,
      loadEarlier: async () => {}, loadLater: async () => {}, reportError: error => { throw error; } });
    for (const row of rows) keyboard.rowRef(row.dataset.msgId!)(row);
  });
  flush();
  const arrow = (row: HTMLElement, key = "ArrowDown") => {
    const event = new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true });
    row.dispatchEvent(event);
    return event;
  };
  return { viewport, rows, reveal, frames, arrow, setActive };
}

it("leaves arrows on a pointer-focused message to native reading scroll", () => {
  const { rows, reveal, arrow } = mountedMessages();
  rows[0].dispatchEvent(new Event("pointerdown", { bubbles: true }));
  rows[0].focus();
  expect(arrow(rows[0]).defaultPrevented).toBe(false);
  expect(arrow(rows[0], "ArrowUp").defaultPrevented).toBe(false);
  expect(reveal).not.toHaveBeenCalled();
});

it("keeps arrows navigating messages after an explicit message command", () => {
  const { viewport, rows, frames, reveal, arrow } = mountedMessages();
  viewport.focus();
  invokeCommand("chat.nextMessage");
  frames.shift()!(0);
  expect(document.activeElement).toBe(rows[0]);
  expect(arrow(rows[0]).defaultPrevented).toBe(true);
  expect(reveal).toHaveBeenLastCalledWith(1);
});

it.each(["wheel", "pointerdown", "touchstart", "PageUp"])("returns to reading scroll after %s", input => {
  const { viewport, rows, frames, reveal, arrow } = mountedMessages();
  viewport.focus();
  invokeCommand("chat.nextMessage");
  frames.shift()!(0);
  if (input === "PageUp") arrow(rows[0], input);
  else rows[0].dispatchEvent(new Event(input, { bubbles: true }));
  reveal.mockClear();
  expect(arrow(rows[0]).defaultPrevented).toBe(false);
  expect(reveal).not.toHaveBeenCalled();
});

it("releases message navigation and pending focus when the transcript deactivates", () => {
  const { viewport, rows, frames, reveal, arrow, setActive } = mountedMessages();
  viewport.focus();
  invokeCommand("chat.nextMessage");
  setActive(false);
  flush();
  reveal.mockClear();
  frames.shift()!(0);
  expect(document.activeElement).toBe(viewport);
  rows[0].focus();
  expect(arrow(rows[0]).defaultPrevented).toBe(false);
  expect(reveal).not.toHaveBeenCalled();
});

it("drops a pending chat.lastMessage focus when the shared navigation sequence advances", async () => {
  let resolveLoad!: () => void;
  let navSeq = 1;
  const viewport = document.createElement("div");
  viewport.tabIndex = 0;
  const row = document.createElement("div");
  row.className = "transcript-viewport-row";
  row.dataset.msgId = "last";
  viewport.append(row);
  document.body.append(viewport);
  const reveal = vi.fn();
  createRoot(stop => {
    dispose = stop;
    const keyboard = createTranscriptKeyboard({
      active: () => true,
      rows: () => [{ key: "last", kind: "assistant" }],
      root: () => viewport,
      viewport: () => viewport,
      reveal,
      loadEarlier: async () => {},
      loadLater: () => new Promise<void>(r => { resolveLoad = r; }),
      navigationSequence: () => navSeq,
      reportError: error => { throw error; },
    });
    keyboard.rowRef("last")(row);
  });
  flush();
  viewport.focus();
  invokeCommand("chat.lastMessage");
  // Another jump advances the shared navigation sequence while loadLater is still pending.
  navSeq += 1;
  resolveLoad();
  await Promise.resolve();
  await Promise.resolve();
  expect(reveal).not.toHaveBeenCalled();
  expect(document.activeElement).toBe(viewport);
});
