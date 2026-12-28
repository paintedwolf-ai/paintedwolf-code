import { createRoot, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import { createHomeComposition } from "./home-composition.ts";
import type { CompositionRecord } from "./launch/home-launch-model.ts";
import { loadHomeLaunches, saveComposition } from "./launch/home-launches.ts";
import { memoryHomeOutbox } from "./launch/home-outbox-memory.ts";
import { flushHomeLaunchWrites, resetHomeLaunchesForTest } from "../test/home-launch-fixture.ts";

it("restores saved attachments and persists the next edit as the same composition", async () => {
  const outbox = memoryHomeOutbox();
  resetHomeLaunchesForTest(outbox);
  await outbox.putBlob("kept", new Blob(["data"]));
  const saved: CompositionRecord = {
    id: "restored-idea", revision: 5, text: "Inspect the previous run", updatedAt: 1,
    chips: [
      { kind: "bytes", itemId: "kept", name: "kept.txt", byteLength: 4, mime: "text/plain", snapshot: "ready" },
      { kind: "bytes", itemId: "lost", name: "lost.txt", byteLength: 4, mime: "text/plain", snapshot: "ready" },
      { kind: "path", itemId: "path", absolutePath: "/project/notes.txt", name: "notes.txt", expected: "document", snapshot: "ready" },
      { kind: "reject", itemId: "blocked", name: "blocked.txt", reason: "File changed" },
    ],
  };
  const { composition, dispose } = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    await composition.restore(saved);
    expect(composition.attachments()).toMatchObject([
      { id: "kept", kind: "web-file", name: "kept.txt", byteLength: 4 },
      { id: "lost", kind: "reject", reason: expect.stringContaining("Choose this file again") },
      { id: "path", kind: "path", absolutePath: "/project/notes.txt" },
      { id: "blocked", kind: "reject", reason: "File changed" },
    ]);
    composition.setText("Updated after restart");
    await composition.restore({ ...saved, id: "stale", text: "From a previous window" });
    await vi.waitFor(() => expect(outbox.manifest().composition).toMatchObject({
      id: saved.id, text: "Updated after restart", mode: "agent",
    }));

    const frozen = flush(composition.take);
    expect(frozen).toMatchObject({ compositionId: saved.id, text: "Updated after restart" });
    expect(frozen.attachments).toHaveLength(4);
    expect(composition.id()).not.toBe(saved.id);
    expect(composition.text()).toBe("");
    expect(composition.attachments()).toEqual([]);
  } finally {
    dispose();
    await flushHomeLaunchWrites();
  }
});

it("preserves a competing draft across mounted take, queued persistence, and reload while saving subsequent edits", async () => {
  const outbox = memoryHomeOutbox();
  resetHomeLaunchesForTest(outbox);
  const { composition, dispose } = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    flush(() => composition.setText("First draft"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("First draft"));

    // Queue a local edit that has not yet painted, then take before paint.
    flush(() => composition.setText("First draft edited"));
    const taken = flush(composition.take);
    expect(taken.text).toBe("First draft edited");

    // Simulate a competing draft written in another window (or editOnHome) before the next paint.
    const competing: CompositionRecord = {
      id: "competing-draft",
      revision: 1,
      text: "Competing draft from another surface",
      mode: "ask",
      chips: [],
      updatedAt: 1_700_000_000_010,
    };
    await saveComposition(competing);

    // Wait past paint and flush all outbox writes; competing draft must survive reload.
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();
    const reloaded = await loadHomeLaunches();
    expect(reloaded.composition).toMatchObject({
      id: "competing-draft",
      text: "Competing draft from another surface",
    });

    // Subsequent new edits in the fresh composition must still save and reload cleanly.
    flush(() => composition.setText("Brand new follow-up draft"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("Brand new follow-up draft"));
    const reloadedAfterEdit = await loadHomeLaunches();
    expect(reloadedAfterEdit.composition).toMatchObject({
      id: composition.id(),
      text: "Brand new follow-up draft",
    });
  } finally {
    dispose();
    await flushHomeLaunchWrites();
  }
});

it("scopes explicit clears to the active draft identity without wiping a newer competing draft", async () => {
  const outbox = memoryHomeOutbox();
  resetHomeLaunchesForTest(outbox);
  const { composition, dispose } = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    flush(() => composition.setText("First local draft"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("First local draft"));

    // Clearing while this window holds the stored draft identity removes it from the outbox.
    flush(() => composition.setText(""));
    await vi.waitFor(() => expect(outbox.manifest().composition).toBeUndefined());

    // Write a second local draft, then have another surface replace the stored draft before explicit clear.
    flush(() => composition.setText("Second local draft"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("Second local draft"));

    await saveComposition({
      id: "other-window-draft",
      revision: 2,
      text: "Draft saved by another window",
      mode: "agent",
      chips: [],
      updatedAt: 1_700_000_000_020,
    });

    flush(() => composition.setText(""));
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();
    expect(outbox.manifest().composition).toMatchObject({
      id: "other-window-draft",
      text: "Draft saved by another window",
    });

    // Editing again still persists the new draft cleanly.
    flush(() => composition.setText("Recovered local edit"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("Recovered local edit"));
  } finally {
    dispose();
    await flushHomeLaunchWrites();
  }
});
