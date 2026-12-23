import { closestCenter } from "@dnd-kit/collision";
import {
  DragDropManager,
  Feedback,
  KeyboardSensor,
  PointerActivationConstraints,
  PointerSensor,
} from "@dnd-kit/dom";
import { Sortable, SortableKeyboardPlugin } from "@dnd-kit/dom/sortable";
import { createSignal, onCleanup, type Accessor } from "solid-js";
import type { ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

export function createContextReorder(
  order: Accessor<readonly ContextNavItemId[]>,
  commit: (source: ContextNavItemId, target: ContextNavItemId) => void,
) {
  const rows = new Map<ContextNavItemId, HTMLLIElement>();
  const [active, setActive] = createSignal<{ id: ContextNavItemId; blockSize: number }>();
  const source = () => active()?.id;
  const [target, setTarget] = createSignal<ContextNavItemId>();
  const manager = new DragDropManager({
    plugins: (defaults) => [
      ...defaults.filter((plugin) => plugin !== Feedback),
      Feedback.configure({ feedback: "move", dropAnimation: null }),
    ],
    sensors: [
      PointerSensor.configure({
        activationConstraints: [new PointerActivationConstraints.Distance({ value: 5 })],
      }),
      KeyboardSensor,
    ],
  });

  let focusFrame: number | undefined;
  const rowId = (id: unknown) => order().find((row) => row === id && rows.has(row));
  const listeners = [
    manager.monitor.addEventListener("dragstart", ({ operation }) => {
      const id = rowId(operation.source?.id);
      const row = id && rows.get(id);
      if (id && row) setActive({ id, blockSize: row.offsetHeight });
    }),
    manager.monitor.addEventListener("dragover", ({ operation }) => {
      setTarget(rowId(operation.target?.id));
    }),
    manager.monitor.addEventListener("dragend", ({ canceled, nativeEvent, operation }) => {
      const from = rowId(operation.source?.id);
      const to = rowId(operation.target?.id);
      setActive(undefined);
      setTarget(undefined);
      if (!canceled && from && to && from !== to) commit(from, to);
      const grip = operation.source?.handle;
      if (nativeEvent instanceof KeyboardEvent && grip instanceof HTMLButtonElement) {
        if (focusFrame !== undefined) cancelAnimationFrame(focusFrame);
        // Restore focus after Solid moves the row and feedback releases it.
        focusFrame = requestAnimationFrame(() => {
          focusFrame = undefined;
          if (grip.isConnected) grip.focus({ preventScroll: true });
        });
      }
    }),
  ];

  onCleanup(() => {
    if (focusFrame !== undefined) cancelAnimationFrame(focusFrame);
    for (const unsubscribe of listeners) unsubscribe();
    manager.destroy();
  });

  return {
    source,
    blockSizeFor(id: ContextNavItemId) {
      const drag = active();
      return drag?.id === id ? drag.blockSize : undefined;
    },
    register(
      id: ContextNavItemId, index: number, row: HTMLLIElement, element: HTMLDivElement, handle: HTMLButtonElement,
    ) {
      rows.set(id, row);
      const sortable = new Sortable({
        id,
        index,
        element,
        target: row,
        handle,
        collisionDetector: closestCenter,
        transition: null,
        // Solid moves the actual rows after the preference is committed.
        plugins: [SortableKeyboardPlugin],
      }, manager);
      return {
        setIndex: (next: number) => { sortable.index = next; },
        dispose: () => {
          if (rows.get(id) === row) rows.delete(id);
          sortable.destroy();
        },
      };
    },
    offsetFor(id: ContextNavItemId) {
      const from = source();
      const to = target();
      if (!from || !to || from === to || id === from) return;
      const list = order();
      const start = list.indexOf(from);
      const end = list.indexOf(to);
      const index = list.indexOf(id);
      if (start < 0 || end < 0 || index < 0) return;
      const step = start < index && index <= end ? -1 : end <= index && index < start ? 1 : 0;
      const adjacent = list[index + step];
      if (!step || !adjacent) return;
      const row = rows.get(id);
      const neighbor = rows.get(adjacent);
      if (row && neighbor) return neighbor.offsetTop - row.offsetTop;
    },
  };
}
