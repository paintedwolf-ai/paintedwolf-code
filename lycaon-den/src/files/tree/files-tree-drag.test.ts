// @vitest-environment jsdom
import { createRoot, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { registerChatAttachmentDrop } from "../../chat/composer/chat-attachment-drag.ts";
import { createFilesTreeDrag } from "./files-tree-drag.ts";

function pointerEvent(type: string, init: { clientX: number; clientY: number; pointerId?: number; button?: number }) {
  const ev = new MouseEvent(type, {
    bubbles: true,
    cancelable: true,
    clientX: init.clientX,
    clientY: init.clientY,
    button: init.button ?? 0,
  });
  Object.defineProperty(ev, "pointerId", { value: init.pointerId ?? 1 });
  return ev as unknown as PointerEvent;
}

describe("files tree drag chat attachment cancellation", () => {
  const originalElementFromPoint = document.elementFromPoint;

  beforeEach(() => {
    vi.clearAllMocks();
  });

  afterEach(() => {
    document.elementFromPoint = originalElementFromPoint;
    document.body.innerHTML = "";
  });

  function setupTreeDrag() {
    const nav = document.createElement("nav");
    const chat = document.createElement("div");
    document.body.append(nav, chat);
    const onDragActive = vi.fn();
    const onDrop = vi.fn();
    const unregisterChat = registerChatAttachmentDrop(chat, { onDragActive, onDrop });
    document.elementFromPoint = vi.fn((x: number, y: number) => (x === 120 && y === 120 ? chat : null));

    const onMovePath = vi.fn(async () => undefined);
    let dispose!: () => void;
    const drag = createRoot((d) => {
      dispose = d;
      return createFilesTreeDrag({
        projectId: () => "proj-1",
        roots: () => [{ id: "r1", label: "repo", path: "/repo", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
        navEl: () => nav,
        movePath: () => onMovePath,
        dirState: () => ({ expanded: false, naming: null, namingDraft: "", createError: null, creating: false }),
        expandDir: async () => undefined,
        reportTreeError: vi.fn(),
      });
    });
    flush();

    return {
      drag,
      onDragActive,
      onDrop,
      onMovePath,
      cleanup: () => {
        drag.cancelDrag();
      flush();
        unregisterChat();
        dispose();
      },
    };
  }

  it("does not attach to chat on pointercancel over the chat drop target and clears the highlight", () => {
    const { drag, onDragActive, onDrop, onMovePath, cleanup } = setupTreeDrag();
    try {
      drag.onRowPointerDown("r1", "src/app.ts", "app.ts", false, pointerEvent("pointerdown", { clientX: 10, clientY: 10, pointerId: 1 }));
      window.dispatchEvent(pointerEvent("pointermove", { clientX: 120, clientY: 120, pointerId: 1 }));
      expect(onDragActive).toHaveBeenLastCalledWith(true);

      window.dispatchEvent(pointerEvent("pointercancel", { clientX: 120, clientY: 120, pointerId: 1 }));
      flush();

      expect(onDrop).not.toHaveBeenCalled();
      expect(onMovePath).not.toHaveBeenCalled();
      expect(onDragActive).toHaveBeenLastCalledWith(false);
      expect(drag.dragSource()).toBeNull();
    } finally {
      cleanup();
    }
  });

  it("attaches to chat on pointerup at the same point and ignores pointercancel from another pointer", () => {
    const { drag, onDragActive, onDrop, onMovePath, cleanup } = setupTreeDrag();
    try {
      drag.onRowPointerDown("r1", "src/app.ts", "app.ts", false, pointerEvent("pointerdown", { clientX: 10, clientY: 10, pointerId: 1 }));
      window.dispatchEvent(pointerEvent("pointermove", { clientX: 120, clientY: 120, pointerId: 1 }));
      expect(onDragActive).toHaveBeenLastCalledWith(true);

      // Cancel from a different pointer must not cancel the active drag.
      window.dispatchEvent(pointerEvent("pointercancel", { clientX: 120, clientY: 120, pointerId: 99 }));
      flush();
      expect(drag.dragSource()?.path).toBe("src/app.ts");
      expect(onDrop).not.toHaveBeenCalled();

      // Releasing the active pointer at the same point commits the chat attachment drop.
      window.dispatchEvent(pointerEvent("pointerup", { clientX: 120, clientY: 120, pointerId: 1 }));
      flush();
      expect(onDrop).toHaveBeenCalledTimes(1);
      expect(onDrop).toHaveBeenCalledWith({
        kind: "path-file",
        projectId: "proj-1",
        rootId: "r1",
        path: "src/app.ts",
        name: "app.ts",
      });
      expect(onMovePath).not.toHaveBeenCalled();
      expect(onDragActive).toHaveBeenLastCalledWith(false);
      expect(drag.dragSource()).toBeNull();
    } finally {
      cleanup();
    }
  });

  it("clears the chat drop highlight when cancelDrag is called directly", () => {
    const { drag, onDragActive, onDrop, cleanup } = setupTreeDrag();
    try {
      drag.onRowPointerDown("r1", "src/app.ts", "app.ts", false, pointerEvent("pointerdown", { clientX: 10, clientY: 10, pointerId: 1 }));
      window.dispatchEvent(pointerEvent("pointermove", { clientX: 120, clientY: 120, pointerId: 1 }));
      expect(onDragActive).toHaveBeenLastCalledWith(true);

      drag.cancelDrag();
      flush();

      expect(onDrop).not.toHaveBeenCalled();
      expect(onDragActive).toHaveBeenLastCalledWith(false);
      expect(drag.dragSource()).toBeNull();
    } finally {
      cleanup();
    }
  });
});
