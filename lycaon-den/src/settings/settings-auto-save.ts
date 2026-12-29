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

  const runSave = async () => {
    scheduled = false;
    if (syncDepth > 0 || !options.isReady() || !options.isDirty() || saving()) {
      return;
    }
    setSaving(true);
    try {
      await options.save();
    } finally {
      setSaving(false);
    }
  };

  const scheduler = createCoalescedAsyncScheduler(runSave, options.delayMs ?? 400);

  const flush = () => {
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
      scheduler.cancel();
    },
    flush,
    /** Apply store/local sync without scheduling a trailing save. */
    runSynced: (fn: () => void) => {
      syncDepth++;
      scheduled = false;
      scheduler.cancel();
      try {
        fn();
      } finally {
        syncDepth--;
      }
    },
  };
}
