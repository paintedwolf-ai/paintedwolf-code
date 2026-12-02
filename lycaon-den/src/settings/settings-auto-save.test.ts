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
});
