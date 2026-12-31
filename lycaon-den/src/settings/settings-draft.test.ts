import { flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { createSettingsDraft } from "./settings-draft.ts";

describe("settings drafts", () => {
  it("hydrates clean fields and preserves typing through a refresh and an older save reply", () => {
    const draft = createSettingsDraft({ command: "" });
    const sync = (apply: () => void) => apply();
    draft.receive({ command: "first" }, sync);
    flush();
    expect(draft.value().command).toBe("first");
    draft.set({ command: "second" });
    draft.receive({ command: "first" }, sync);
    flush();
    expect(draft.value().command).toBe("second");
    draft.set({ command: "third" });
    draft.receive({ command: "second" }, sync);
    flush();
    expect(draft.value().command).toBe("third");
    expect(draft.dirty()).toBe(true);
    draft.receive({ command: "third" }, sync);
    flush();
    expect(draft.dirty()).toBe(false);
    draft.receive({ command: "external" }, sync);
    flush();
    expect(draft.value().command).toBe("external");
  });

  it("keeps a revert made while a save is in flight, but takes over external changes when no save is in flight", () => {
    const draft = createSettingsDraft({ command: "A" });
    const sync = (apply: () => void) => apply();

    // Typing and undoing without any save still accepts an external update.
    draft.set({ command: "B" });
    draft.set({ command: "A" });
    draft.receive({ command: "C" }, sync);
    flush();
    expect(draft.value().command).toBe("C");
    expect(draft.dirty()).toBe(false);

    // Reverting to C while a save of D is in flight survives the D reply.
    draft.set({ command: "D" });
    const token = draft.beginSave();
    draft.set({ command: "C" });
    expect(draft.acknowledgeSave({ command: "D" }, token, sync)).toBe(false);
    draft.endSave(token);
    flush();
    expect(draft.value().command).toBe("C");
    expect(draft.dirty()).toBe(true);
  });

  it("resets active save tracking across scope generations so older saves cannot block or overwrite a new scope", () => {
    const draft = createSettingsDraft({ command: "A" });
    const sync = (apply: () => void) => apply();

    draft.set({ command: "A-edited" });
    const oldToken = draft.beginSave();

    // Switching scopes starts a new generation and clears activeSaves.
    draft.reset({ command: "" }, sync);
    expect(draft.receive({ command: "B" }, sync)).toBe(true);
    flush();
    expect(draft.value().command).toBe("B");

    // A late save completion from the older generation must be ignored.
    expect(draft.acknowledgeSave({ command: "A-edited" }, oldToken, sync)).toBe(false);
    draft.endSave(oldToken);
    flush();
    expect(draft.value().command).toBe("B");
    expect(draft.dirty()).toBe(false);
  });
});
