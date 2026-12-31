import { createRoot } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createSettingsAutoSave } from "./settings-auto-save.ts";

function autoSaveFixture() {
  vi.useFakeTimers();
  const save = vi.fn().mockResolvedValue(undefined);
  return createRoot(dispose => {
    onTestFinished(() => {
      dispose();
      vi.useRealTimers();
    });
    const autoSave = createSettingsAutoSave({
      delayMs: 200,
      isReady: () => true,
      isDirty: () => true,
      save,
    });
    return { autoSave, save };
  });
}

describe("createSettingsAutoSave", () => {
  it("debounces dirty saves", async () => {
    const { autoSave, save } = autoSaveFixture();
    autoSave.schedule();
    autoSave.schedule();
    expect(save).not.toHaveBeenCalled();

    await vi.advanceTimersByTimeAsync(200);
    expect(save).toHaveBeenCalledTimes(1);
  });

  it("runSynced suppresses trailing saves during store hydration", async () => {
    const { autoSave, save } = autoSaveFixture();
    autoSave.runSynced(() => {
      autoSave.schedule();
    });
    await vi.advanceTimersByTimeAsync(200);
    expect(save).not.toHaveBeenCalled();
  });

  it("flushes a valid pending edit on cleanup instead of dropping it", async () => {
    vi.useFakeTimers();
    const save = vi.fn().mockResolvedValue(undefined);
    let disposeRoot: (() => void) | undefined;
    try {
      const autoSave = createRoot((dispose) => {
        disposeRoot = dispose;
        return createSettingsAutoSave({
          delayMs: 400,
          isReady: () => true,
          isDirty: () => true,
          save,
        });
      });
      autoSave.schedule();
      await vi.advanceTimersByTimeAsync(100);
      expect(save).not.toHaveBeenCalled();

      disposeRoot?.();
      expect(save).toHaveBeenCalledTimes(1);
    } finally {
      disposeRoot?.();
      vi.useRealTimers();
    }
  });

  it("does not flush on cleanup after explicit cancel, runSynced, or becoming clean", async () => {
    vi.useFakeTimers();
    try {
      const saveAfterCancel = vi.fn().mockResolvedValue(undefined);
      createRoot((dispose) => {
        const autoSave = createSettingsAutoSave({
          delayMs: 400,
          isReady: () => true,
          isDirty: () => true,
          save: saveAfterCancel,
        });
        autoSave.schedule();
        autoSave.cancel();
        dispose();
      });
      expect(saveAfterCancel).not.toHaveBeenCalled();

      const saveAfterHostSync = vi.fn().mockResolvedValue(undefined);
      createRoot((dispose) => {
        const autoSave = createSettingsAutoSave({
          delayMs: 400,
          isReady: () => true,
          isDirty: () => true,
          save: saveAfterHostSync,
        });
        autoSave.schedule();
        autoSave.runSynced(() => {});
        dispose();
      });
      expect(saveAfterHostSync).not.toHaveBeenCalled();

      let dirty = true;
      const saveWhenClean = vi.fn().mockResolvedValue(undefined);
      createRoot((dispose) => {
        const autoSave = createSettingsAutoSave({
          delayMs: 400,
          isReady: () => true,
          isDirty: () => dirty,
          save: saveWhenClean,
        });
        autoSave.schedule();
        dirty = false;
        dispose();
      });
      expect(saveWhenClean).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  it("waits for an in-flight save before flushing a second edit on cleanup with the updated revision", async () => {
    vi.useFakeTimers();
    let stored = "initial";
    let revision = "rev-1";
    let draft = "first";
    let releaseFirstSave!: () => void;
    const savedCalls: Array<{ value: string; revision: string }> = [];
    const save = vi.fn(async () => {
      const value = draft;
      const expectedRevision = revision;
      savedCalls.push({ value, revision: expectedRevision });
      if (savedCalls.length === 1) {
        await new Promise<void>((resolve) => {
          releaseFirstSave = resolve;
        });
        stored = value;
        revision = "rev-2";
        return;
      }
      stored = value;
      revision = "rev-3";
    });
    let disposeRoot: (() => void) | undefined;
    try {
      const autoSave = createRoot((dispose) => {
        disposeRoot = dispose;
        return createSettingsAutoSave({
          delayMs: 400,
          isReady: () => true,
          isDirty: () => draft !== stored,
          save,
        });
      });

      autoSave.schedule();
      await vi.advanceTimersByTimeAsync(400);
      expect(save).toHaveBeenCalledTimes(1);

      draft = "second";
      autoSave.schedule();
      disposeRoot?.();
      expect(save).toHaveBeenCalledTimes(1);

      releaseFirstSave();
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();

      expect(save).toHaveBeenCalledTimes(2);
      expect(savedCalls).toEqual([
        { value: "first", revision: "rev-1" },
        { value: "second", revision: "rev-2" },
      ]);
    } finally {
      disposeRoot?.();
      vi.useRealTimers();
    }
  });

  it("flushes a revert back to the pre-save value made during an in-flight save before cleanup", async () => {
    vi.useFakeTimers();
    let stored = "initial";
    let draft = "first";
    let releaseFirstSave!: () => void;
    const savedValues: string[] = [];
    const save = vi.fn(async () => {
      const value = draft;
      savedValues.push(value);
      if (savedValues.length === 1) {
        await new Promise<void>((resolve) => {
          releaseFirstSave = resolve;
        });
      }
      stored = value;
    });
    let disposeRoot: (() => void) | undefined;
    try {
      const autoSave = createRoot((dispose) => {
        disposeRoot = dispose;
        return createSettingsAutoSave({
          delayMs: 400,
          isReady: () => true,
          isDirty: () => draft !== stored,
          save,
        });
      });

      autoSave.schedule();
      await vi.advanceTimersByTimeAsync(400);
      expect(save).toHaveBeenCalledTimes(1);

      // Revert back to the old stored value while the first save is still in flight, then leave.
      draft = "initial";
      autoSave.schedule();
      disposeRoot?.();

      releaseFirstSave();
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();

      expect(save).toHaveBeenCalledTimes(2);
      expect(savedValues).toEqual(["first", "initial"]);
      expect(stored).toBe("initial");
    } finally {
      disposeRoot?.();
      vi.useRealTimers();
    }
  });
});
