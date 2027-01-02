import { onCleanup } from "solid-js";

/** How long typing settles before a surface asks the host again. */
export const TYPING_SETTLE_MS = 280;

export type DebouncedFn = (() => void) & { cancel: () => void };

/** Coalesces typing into one call and cancels it when the owning scope closes. */
export function createDebounced(
  run: () => void,
  delayMs: number = TYPING_SETTLE_MS,
): DebouncedFn {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const cancel = () => {
    if (timer) {
      clearTimeout(timer);
      timer = undefined;
    }
  };
  onCleanup(cancel);
  const schedule: DebouncedFn = () => {
    cancel();
    timer = setTimeout(() => {
      timer = undefined;
      run();
    }, delayMs);
  };
  schedule.cancel = cancel;
  return schedule;
}
