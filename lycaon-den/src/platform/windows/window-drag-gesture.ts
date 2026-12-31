import { usesCustomWindowChrome } from "../runtime.ts";

/** Starts a window drag once a primary press moves past click distance. */
export function dragWindowOnMove(e: PointerEvent, onDrag: () => void) {
  if (e.button !== 0 || !usesCustomWindowChrome()) return;
  const pointerId = e.pointerId;
  const startX = e.clientX;
  const startY = e.clientY;
  const onMove = (ev: PointerEvent) => {
    if (ev.pointerId !== pointerId) return;
    if (Math.abs(ev.clientX - startX) + Math.abs(ev.clientY - startY) < 6) {
      return;
    }
    onDrag();
    teardown();
    void import("@tauri-apps/api/window")
      .then(({ getCurrentWindow }) => getCurrentWindow().startDragging())
      .catch((error: unknown) => {
        console.debug("[window-chrome] window drag start failed", error);
      });
  };
  const onEnd = (ev: PointerEvent) => {
    if (ev.pointerId !== pointerId) return;
    teardown();
  };
  const teardown = () => {
    window.removeEventListener("pointermove", onMove);
    window.removeEventListener("pointerup", onEnd);
    window.removeEventListener("pointercancel", onEnd);
  };
  window.addEventListener("pointermove", onMove);
  window.addEventListener("pointerup", onEnd);
  window.addEventListener("pointercancel", onEnd);
}
