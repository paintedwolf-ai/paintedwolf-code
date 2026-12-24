/** Capped exponential reconnect delay. */
export function reconnectDelayMs(attempt: number): number {
  return Math.min(60_000, 1000 * 2 ** Math.min(attempt, 6));
}

/** Consecutive failures of one stream, and the wait before it opens again. */
export type ReconnectBackoff = {
  attempts: () => number;
  /** The stream delivered again. */
  reset: () => void;
  /** Counts one failure and returns the wait that follows it. */
  fail: () => number;
  wait: (delayMs: number) => Promise<void>;
  /** Ends the current wait and forgets earlier failures. */
  wake: () => void;
};

export function createReconnectBackoff(): ReconnectBackoff {
  let attempts = 0;
  let endWait: (() => void) | undefined;
  return {
    attempts: () => attempts,
    reset: () => { attempts = 0; },
    fail: () => reconnectDelayMs(attempts += 1),
    wait: (delayMs) => new Promise((resolve) => {
      const finish = () => {
        clearTimeout(timer);
        endWait = undefined;
        resolve();
      };
      const timer = setTimeout(finish, delayMs);
      endWait = finish;
    }),
    wake: () => {
      attempts = 0;
      endWait?.();
    },
  };
}
