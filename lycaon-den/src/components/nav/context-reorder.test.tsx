import { createRoot, createSignal, flush, onCleanup } from "solid-js";
import { expect, it, vi } from "vitest";
import { createContextReorder } from "./context-reorder.ts";
import type { ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

type DragEvent = {
  canceled?: boolean;
  operation: { source: { id: string }; target?: { id: string } };
};

const adapter = vi.hoisted(() => ({
  listeners: new Map<string, (event: DragEvent) => void>(),
  destroyManager: vi.fn(),
  destroyRow: vi.fn(),
}));

vi.mock("@dnd-kit/dom", () => ({
  DragDropManager: class {
    destroy = adapter.destroyManager;
    monitor = {
      addEventListener(name: string, handler: (event: DragEvent) => void) {
        adapter.listeners.set(name, handler);
        return () => adapter.listeners.delete(name);
      },
    };
  },
  Feedback: { configure: vi.fn() },
  PointerSensor: { configure: vi.fn() },
  PointerActivationConstraints: { Distance: class {} },
  KeyboardSensor: class {},
}));

vi.mock("@dnd-kit/dom/sortable", () => ({
  Sortable: class { destroy = adapter.destroyRow; },
  SortableKeyboardPlugin: class {},
}));

function emit(name: string, source: string, target?: string, canceled = false) {
  adapter.listeners.get(name)!({
    canceled, operation: { source: { id: source }, target: target ? { id: target } : undefined },
  });
  flush();
}

it("previews displaced rows and commits only a changed drop between current rows", () => {
  const ids: ContextNavItemId[] = ["search", "files", "security"];
  const [order, setOrder] = createSignal(ids);
  const commit = vi.fn();
  const root = createRoot((dispose) => {
    const reorder = createContextReorder(order, commit);
    ids.forEach((id, index) => {
      const row = document.createElement("li");
      Object.defineProperty(row, "offsetTop", { value: index * 32 });
      Object.defineProperty(row, "offsetHeight", { value: 28 });
      onCleanup(reorder.register(
        id, index, row, document.createElement("div"), document.createElement("button"),
      ).dispose);
    });
    return { reorder, dispose };
  });
  try {
    const { reorder } = root;
    emit("dragstart", "search");
    emit("dragover", "search", "security");
    expect(reorder.source()).toBe("search");
    expect(reorder.blockSizeFor("search")).toBe(28);
    expect(reorder.blockSizeFor("files")).toBeUndefined();
    expect(reorder.offsetFor("search")).toBeUndefined();
    expect(reorder.offsetFor("files")).toBe(-32);
    expect(reorder.offsetFor("security")).toBe(-32);
    emit("dragend", "search", "security", true);
    expect(reorder.offsetFor("files")).toBeUndefined();
    expect(reorder.blockSizeFor("search")).toBeUndefined();

    emit("dragstart", "security");
    emit("dragover", "security", "search");
    expect(reorder.offsetFor("search")).toBe(32);
    expect(reorder.offsetFor("files")).toBe(32);
    emit("dragend", "security", "security");

    setOrder(["search", "files"]);
    flush();
    emit("dragend", "search", "security");
    expect(commit).not.toHaveBeenCalled();
    emit("dragend", "search", "files");
    expect(commit).toHaveBeenCalledExactlyOnceWith("search", "files");
  } finally {
    root.dispose();
  }
  expect(adapter.listeners.size).toBe(0);
  expect(adapter.destroyManager).toHaveBeenCalledOnce();
  expect(adapter.destroyRow).toHaveBeenCalledTimes(3);
});
