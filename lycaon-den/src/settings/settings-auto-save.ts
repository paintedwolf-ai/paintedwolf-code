import { createSignal, onCleanup } from "solid-js";
import { createCoalescedAsyncScheduler } from "../store/coalesced-async.ts";

type Options = {
  delayMs?: number;
  isReady: () => boolean;
  isDirty: () => boolean;
  save: () => Promise<void>;
};

/** Debounced auto-save for settings editors (no explicit Save button). */
export function createSettingsAutoSave(options: Options) {
  const [saving, setSaving] = createSignal(false);
  let syncDepth = 0;
  let scheduled = false;
  let flushAfterSave = false;

  const runSave = async () => {
    scheduled = false;
    if (syncDepth > 0 || !options.isReady() || !options.isDirty() || saving()) {
      return;
    }
    setSaving(true);
    let shouldFlush = false;
    try {
      await options.save();
    } finally {
      setSaving(false);
      if (flushAfterSave) {
        flushAfterSave = false;
        shouldFlush = true;
      }
    }
    if (shouldFlush) {
      await runSave();
    }
  };

  const scheduler = createCoalescedAsyncScheduler(runSave, options.delayMs ?? 400);

  const flush = () => {
    if (saving()) {
      if (scheduled || (syncDepth === 0 && options.isReady() && options.isDirty())) {
        scheduled = false;
        scheduler.cancel();
        flushAfterSave = true;
      }
      return;
    }
    if (!scheduled) return;
    scheduled = false;
    scheduler.cancel();
    void runSave();
  };

  onCleanup(() => flush());

  return {
    saving,
    hasPending: () => scheduled,
    schedule: () => {
      if (syncDepth > 0 || !options.isReady() || !options.isDirty()) return;
      scheduled = true;
      scheduler.schedule();
    },
    cancel: () => {
      scheduled = false;
      flushAfterSave = false;
      scheduler.cancel();
    },
    flush,
    /** Apply store/local sync without scheduling a trailing save. */
    runSynced: (fn: () => void) => {
      syncDepth++;
      scheduled = false;
      flushAfterSave = false;
      scheduler.cancel();
      try {
        fn();
      } finally {
        syncDepth--;
      }
    },
  };
}
