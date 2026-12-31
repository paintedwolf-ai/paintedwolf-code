// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { dragWindowOnMove } from "./window-drag-gesture.ts";

const startDragging = vi.hoisted(() => vi.fn(async () => undefined));

vi.mock("../runtime.ts", () => ({
  usesCustomWindowChrome: () => true,
}));

vi.mock("@tauri-apps/api/window", () => ({
  getCurrentWindow: () => ({ startDragging }),
}));

function pointerEvent(type: string, init: { pointerId: number; button?: number; clientX: number; clientY: number }): PointerEvent {
  const event = new Event(type) as PointerEvent;
  Object.defineProperties(event, {
    pointerId: { value: init.pointerId },
    button: { value: init.button ?? 0 },
    clientX: { value: init.clientX },
    clientY: { value: init.clientY },
  });
  return event;
}

describe("dragWindowOnMove", () => {
  afterEach(() => {
    startDragging.mockClear();
    vi.restoreAllMocks();
  });

  it("handles a refused native drag start", async () => {
    const debug = vi.spyOn(console, "debug").mockImplementation(() => {});
    const refused = new Error("native drag unavailable");
    startDragging.mockRejectedValueOnce(refused);
    dragWindowOnMove(pointerEvent("pointerdown", { pointerId: 1, clientX: 10, clientY: 10 }), vi.fn());
    window.dispatchEvent(pointerEvent("pointermove", { pointerId: 1, clientX: 40, clientY: 40 }));
    await vi.waitFor(() => expect(debug).toHaveBeenCalledWith(expect.any(String), refused));
  });

  it("ignores moves and ends from a second pointer while tracking the initiating pointerId", async () => {
    const onDrag = vi.fn();
    dragWindowOnMove(pointerEvent("pointerdown", { pointerId: 1, button: 0, clientX: 10, clientY: 10 }), onDrag);

    // A second pointer moving past drag threshold must not start the drag.
    window.dispatchEvent(pointerEvent("pointermove", { pointerId: 2, clientX: 80, clientY: 80 }));
    expect(onDrag).not.toHaveBeenCalled();

    // A second pointer ending must not tear down the first pointer's gesture.
    window.dispatchEvent(pointerEvent("pointerup", { pointerId: 2, clientX: 80, clientY: 80 }));
    window.dispatchEvent(pointerEvent("pointercancel", { pointerId: 2, clientX: 80, clientY: 80 }));

    // The initiating pointer moving past threshold starts the drag.
    window.dispatchEvent(pointerEvent("pointermove", { pointerId: 1, clientX: 20, clientY: 20 }));
    expect(onDrag).toHaveBeenCalledTimes(1);
    await vi.waitFor(() => expect(startDragging).toHaveBeenCalledTimes(1));

    // Subsequent moves do not re-trigger after teardown.
    window.dispatchEvent(pointerEvent("pointermove", { pointerId: 1, clientX: 40, clientY: 40 }));
    expect(onDrag).toHaveBeenCalledTimes(1);
  });
});
