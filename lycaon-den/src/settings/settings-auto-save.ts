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
  let scheduled = false;
  let inFlight = false;
  let flushAfterSave = false;

  const runSave = async () => {
    if (inFlight) {
      if (options.isReady()) {
        flushAfterSave = true;
      }
      return;
    }
    scheduled = false;
    if (!options.isReady() || !options.isDirty()) {
      return;
    }
    inFlight = true;
    setSaving(true);
    let shouldFlush = false;
    try {
      await options.save();
    } finally {
      inFlight = false;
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
    if (inFlight) {
      if (scheduled || options.isReady()) {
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
    schedule: () => {
      if (!options.isReady() || (!inFlight && !options.isDirty())) return;
      scheduled = true;
      scheduler.schedule();
    },
  };
}
