import { createRoot, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import { createHomeComposition } from "./home-composition.ts";
import type { CompositionRecord } from "./launch/home-launch-model.ts";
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
