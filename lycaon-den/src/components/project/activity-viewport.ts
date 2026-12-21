import { focusWithoutScroll } from "../../platform/interaction/focus.ts";

const rows = (viewport: HTMLElement) =>
  Array.from(viewport.querySelectorAll<HTMLElement>("[data-activity-row]"));

export function revealActivityControl(viewport: HTMLElement, element: HTMLElement) {
  const box = viewport.getBoundingClientRect();
  const item = element.getBoundingClientRect();
  if (item.top < box.top || item.bottom > box.bottom) {
    viewport.scrollTop += item.top - box.top;
  }
  focusWithoutScroll(element);
}

/** Preserve a visible row's offset even when another row arrives above it. */
export function captureActivityPosition(viewport: HTMLElement, invoker: HTMLElement | null) {
  const scrollTop = viewport.scrollTop;
  const top = viewport.getBoundingClientRect().top;
  const before = rows(viewport);
  const visible = before.find(row =>
    !row.parentElement?.closest("[data-activity-row]") && row.getBoundingClientRect().bottom > top);
  const offset = visible ? visible.getBoundingClientRect().top - top : 0;
  const anchor = visible?.dataset.activityRow;
  const origin = invoker?.closest<HTMLElement>("[data-activity-row]");
  const originKey = origin?.dataset.activityRow;
  const keys = before.map(row => row.dataset.activityRow);
  const index = Math.max(0, keys.indexOf(originKey ?? anchor));
  const action = invoker?.matches('[aria-haspopup="menu"]') ? "menu" : invoker?.dataset.activityAction;

  return (next: HTMLElement, title: HTMLElement) => {
    const after = new Map(rows(next).map(row => [row.dataset.activityRow, row]));
    const target = after.get(anchor);
    const desired = target
      ? next.scrollTop + target.getBoundingClientRect().top - next.getBoundingClientRect().top - offset
      : scrollTop;
    next.scrollTop = Math.max(0, Math.min(desired, next.scrollHeight - next.clientHeight));
    const parent = originKey ? after.get(originKey) : next.closest(".den-browse-stage");
    const trigger = action === "menu"
      ? parent?.querySelector<HTMLElement>('[aria-haspopup="menu"]')
      : Array.from(parent?.querySelectorAll<HTMLElement>("[data-activity-action]") ?? [])
          .find(control => control.dataset.activityAction === action);
    if (focusWithoutScroll(trigger)) return;
    for (let distance = 0; distance < keys.length; distance++) {
      const row = after.get(keys[index - distance]) ?? after.get(keys[index + distance]);
      if (!row) continue;
      for (const button of row.querySelectorAll<HTMLElement>("button:enabled")) {
        if (focusWithoutScroll(button)) {
          revealActivityControl(next, button);
          return;
        }
      }
    }
    focusWithoutScroll(title);
  };
}

export function revealActivityRow(viewport: HTMLElement, key: string) {
  const row = rows(viewport).find(element => element.dataset.activityRow === key);
  if (row) revealActivityControl(viewport, row.querySelector<HTMLElement>("button:enabled") ?? row);
}
