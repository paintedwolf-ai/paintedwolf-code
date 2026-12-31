import { createRoot, flush } from "solid-js";
import { expect, it, vi } from "vitest";
import { createHomeComposition } from "./home-composition.ts";
import type { CompositionRecord } from "./launch/home-launch-model.ts";
import {
  clearCompositionIfUnchanged,
  loadHomeLaunches,
  rememberHost,
  restoreLaunchToComposition,
  saveComposition,
  submitHomeLaunch,
} from "./launch/home-launches.ts";
import type { HomeOutbox } from "./launch/home-outbox.ts";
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
    await saveComposition(competing, null);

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
    }, null);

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

it("keeps both windows' changes when two windows restore one draft and each edits once, then lets a follow-up edit advance past stored revision", async () => {
  const saved: CompositionRecord = {
    id: "shared-draft",
    revision: 1,
    text: "Original shared draft",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_001,
  };
  const outbox = memoryHomeOutbox({ format: 1, revision: 1, launches: [], composition: saved });
  resetHomeLaunchesForTest(outbox);

  const w1 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  const w2 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    await w1.composition.restore(saved);
    await w2.composition.restore(saved);
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();

    // Window 1 edits once and persists.
    flush(() => w1.composition.setText("Window 1 edit"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("Window 1 edit"));

    // Window 2 edits once from the same restored base: save is refused, preserving Window 1's stored edit
    // and keeping Window 2's local text intact.
    flush(() => w2.composition.setText("Window 2 edit"));
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();
    expect(outbox.manifest().composition?.text).toBe("Window 1 edit");
    expect(w2.composition.text()).toBe("Window 2 edit");

    // Window 2's next edit advances past the stored revision and persists.
    flush(() => w2.composition.setText("Window 2 edit refined"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("Window 2 edit refined"));
  } finally {
    w1.dispose();
    w2.dispose();
    await flushHomeLaunchWrites();
  }
});

it("keeps another window's edit when a second window empties the same restored draft", async () => {
  const saved: CompositionRecord = {
    id: "shared-clear-draft",
    revision: 1,
    text: "Restored draft",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_002,
  };
  const outbox = memoryHomeOutbox({ format: 1, revision: 1, launches: [], composition: saved });
  resetHomeLaunchesForTest(outbox);

  const w1 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  const w2 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    await w1.composition.restore(saved);
    await w2.composition.restore(saved);
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();

    flush(() => w1.composition.setText("Kept edit from window 1"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("Kept edit from window 1"));

    flush(() => w2.composition.setText(""));
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();
    expect(outbox.manifest().composition?.text).toBe("Kept edit from window 1");
  } finally {
    w1.dispose();
    w2.dispose();
    await flushHomeLaunchWrites();
  }
});

it("stores the last text when typing quickly in one window across overlapping saves", async () => {
  const outbox = memoryHomeOutbox();
  resetHomeLaunchesForTest(outbox);
  const { composition, dispose } = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    flush(() => composition.setText("a"));
    flush(() => composition.setText("ab"));
    flush(() => composition.setText("abc"));
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    flush(() => composition.setText("abcd"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("abcd"));
  } finally {
    dispose();
    await flushHomeLaunchWrites();
  }
});

it("clears a saved draft with a trailing newline after sending it", async () => {
  const outbox = memoryHomeOutbox();
  resetHomeLaunchesForTest(outbox);
  const { composition, dispose } = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    flush(() => composition.setText("Ship release\n"));
    await vi.waitFor(() => expect(outbox.manifest().composition?.text).toBe("Ship release\n"));

    const frozen = flush(composition.take);
    const committed = vi.fn();
    const launchId = submitHomeLaunch(
      {
        text: frozen.text.trim(),
        mode: "agent",
        chips: [],
        compositionId: frozen.compositionId,
        compositionRevision: frozen.compositionRevision,
      },
      committed,
    );
    await vi.waitFor(() => expect(committed).toHaveBeenCalledWith(launchId));
    await flushHomeLaunchWrites();
    expect(outbox.manifest().composition).toBeUndefined();
  } finally {
    dispose();
    await flushHomeLaunchWrites();
  }
});

function createGatedOutbox(initial?: Parameters<typeof memoryHomeOutbox>[0]) {
  const inner = memoryHomeOutbox(initial);
  let holdReads = false;
  let waiters: Array<() => void> = [];
  const putBlobSpy = vi.fn((id: string, bytes: Blob) => inner.putBlob(id, bytes));
  const outbox: HomeOutbox = {
    async read() {
      if (holdReads) {
        await new Promise<void>((resolve) => { waiters.push(resolve); });
      }
      return inner.read();
    },
    commit: (next, expectedRevision) => inner.commit(next, expectedRevision),
    putBlob: (id, bytes) => putBlobSpy(id, bytes),
    readBlob: (id) => inner.readBlob(id),
    sweep: () => inner.sweep(),
    fingerprint: (path) => inner.fingerprint(path),
  };
  return {
    outbox,
    inner,
    putBlobSpy,
    hold() { holdReads = true; },
    release() {
      holdReads = false;
      const pending = waiters;
      waiters = [];
      for (const resolve of pending) resolve();
    },
    releaseOne() {
      const next = waiters.shift();
      next?.();
    },
    waitingReads() { return waiters.length; },
  };
}

it("returns saved or refused instead of superseded when an earlier manifest write commits the waiting save", async () => {
  const gated = createGatedOutbox();
  resetHomeLaunchesForTest(gated.outbox);

  // Hold the read of an earlier unrelated manifest write so it picks up the waiting save.
  gated.hold();
  rememberHost({ storeId: "store-1", personId: "person-1" });
  await vi.waitFor(() => expect(gated.waitingReads()).toBe(1));

  const firstDraft: CompositionRecord = {
    id: "held-draft",
    revision: 1,
    text: "Saved by earlier write",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_100,
  };
  const savedPromise = saveComposition(firstDraft, null);
  gated.release();
  expect(await savedPromise).toEqual({ status: "saved" });
  expect(gated.inner.manifest().composition?.text).toBe("Saved by earlier write");

  // Same race when the waiting save is refused by another window's change.
  const competing: CompositionRecord = {
    ...firstDraft,
    revision: 2,
    text: "Other window edit",
  };
  await gated.inner.commit({ ...gated.inner.manifest(), composition: competing }, gated.inner.manifest().revision);

  gated.hold();
  rememberHost({ storeId: "store-2", personId: "person-1" });
  await vi.waitFor(() => expect(gated.waitingReads()).toBe(1));

  const refusedPromise = saveComposition(
    { ...firstDraft, revision: 2, text: "Stale edit" },
    { text: "Saved by earlier write", mode: "agent", chips: [] },
  );
  gated.release();
  expect(await refusedPromise).toEqual({
    status: "refused",
    stored: expect.objectContaining({ id: "held-draft", revision: 2, text: "Other window edit" }),
  });

  // Only a newer entry replacing an uncommitted entry produces superseded.
  gated.hold();
  const supersededPromise = saveComposition(
    { ...firstDraft, revision: 3, text: "Will be replaced" },
    { text: "Other window edit", mode: "agent", chips: [] },
  );
  const replacementPromise = saveComposition(
    { ...firstDraft, revision: 4, text: "Final replacement" },
    { text: "Will be replaced", mode: "agent", chips: [] },
  );
  gated.release();
  expect(await supersededPromise).toEqual({ status: "superseded" });
  expect(await replacementPromise).toEqual({ status: "saved" });
  expect(gated.inner.manifest().composition?.text).toBe("Final replacement");
});

it("refuses clearing another window's edit even after two local edits raise maxRevision above stored revision", async () => {
  const saved: CompositionRecord = {
    id: "clear-after-two-edits",
    revision: 1,
    text: "Original",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_200,
  };
  const gated = createGatedOutbox({ format: 1, revision: 1, launches: [], composition: saved });
  resetHomeLaunchesForTest(gated.outbox);

  const w1 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  const w2 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    await w1.composition.restore(saved);
    await w2.composition.restore(saved);
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();

    // Window 1 saves revision 2.
    flush(() => w1.composition.setText("Window 1 kept"));
    await vi.waitFor(() => expect(gated.inner.manifest().composition?.text).toBe("Window 1 kept"));

    // Window 2 edits once (rev 2) and then clears (rev 3 > stored rev 2) while reads are held.
    gated.hold();
    flush(() => w2.composition.setText("Temporary local edit"));
    flush(() => w2.composition.setText(""));
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    gated.release();
    await flushHomeLaunchWrites();

    expect(w2.composition.revision()).toBeGreaterThan(w1.composition.revision());
    expect(gated.inner.manifest().composition).toMatchObject({
      id: "clear-after-two-edits",
      revision: w1.composition.revision(),
      text: "Window 1 kept",
    });
  } finally {
    w1.dispose();
    w2.dispose();
    await flushHomeLaunchWrites();
  }
});

it("refuses saving after two local edits against a stale base, adopts the stored base, and saves the next edit", async () => {
  const saved: CompositionRecord = {
    id: "save-after-two-edits",
    revision: 1,
    text: "Original",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_300,
  };
  const gated = createGatedOutbox({ format: 1, revision: 1, launches: [], composition: saved });
  resetHomeLaunchesForTest(gated.outbox);

  const w1 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  const w2 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    await w1.composition.restore(saved);
    await w2.composition.restore(saved);
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();

    // Window 1 saves revision 2.
    flush(() => w1.composition.setText("Window 1 change"));
    await vi.waitFor(() => expect(gated.inner.manifest().composition?.text).toBe("Window 1 change"));

    // Window 2 makes two edits (advancing to rev 3 > stored rev 2) from the stale Original base.
    gated.hold();
    flush(() => w2.composition.setText("Window 2 step 1"));
    flush(() => w2.composition.setText("Window 2 step 2"));
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    gated.release();
    await flushHomeLaunchWrites();

    // Refused: Window 1's stored edit is preserved and Window 2 keeps its typed text.
    expect(gated.inner.manifest().composition?.text).toBe("Window 1 change");
    expect(w2.composition.text()).toBe("Window 2 step 2");

    // Next edit in Window 2 now carries Window 1's stored content as its base and saves.
    flush(() => w2.composition.setText("Window 2 step 3"));
    await vi.waitFor(() => expect(gated.inner.manifest().composition?.text).toBe("Window 2 step 3"));
  } finally {
    w1.dispose();
    w2.dispose();
    await flushHomeLaunchWrites();
  }
});

it("stops attachment staging on a refused save and keeps clearCompositionIfUnchanged checking expected content", async () => {
  const saved: CompositionRecord = {
    id: "refused-attach-draft",
    revision: 1,
    text: "Original",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_400,
  };
  const gated = createGatedOutbox({ format: 1, revision: 1, launches: [], composition: saved });
  resetHomeLaunchesForTest(gated.outbox);

  const w1 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  const w2 = createRoot((dispose) => ({
    composition: createHomeComposition({ mode: () => "agent" }),
    dispose,
  }));
  try {
    await w1.composition.restore(saved);
    await w2.composition.restore(saved);
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
    await flushHomeLaunchWrites();

    flush(() => w1.composition.setText("Window 1 edit"));
    await vi.waitFor(() => expect(gated.inner.manifest().composition?.text).toBe("Window 1 edit"));

    // Window 2 attaches a file from the stale base: save is refused, so putBlob must not run.
    gated.hold();
    flush(() => {
      w2.composition.setAttachments([{
        id: "refused-blob",
        kind: "web-file",
        name: "notes.txt",
        file: new File(["hello"], "notes.txt", { type: "text/plain" }),
        mime: "text/plain",
        byteLength: 5,
      }]);
    });
    await vi.waitFor(() => expect(gated.waitingReads()).toBeGreaterThanOrEqual(1));
    gated.release();
    await flushHomeLaunchWrites();

    expect(gated.putBlobSpy).not.toHaveBeenCalled();
    expect(gated.inner.manifest().composition?.text).toBe("Window 1 edit");

    // clearCompositionIfUnchanged with a higher maxRevision still refuses when content changed.
    await clearCompositionIfUnchanged("refused-attach-draft", 5, {
      text: "Original",
      mode: "agent",
      chips: [],
    });
    expect(gated.inner.manifest().composition?.text).toBe("Window 1 edit");
  } finally {
    w1.dispose();
    w2.dispose();
    await flushHomeLaunchWrites();
  }
});

it("compares base and expected content without trimming spaces while keeping sent-draft trimming", async () => {
  const saved: CompositionRecord = {
    id: "spaces-draft",
    revision: 1,
    text: "Hello",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_500,
  };
  const gated = createGatedOutbox({ format: 1, revision: 1, launches: [], composition: saved });
  resetHomeLaunchesForTest(gated.outbox);

  // Another window adds a trailing space.
  const withSpace: CompositionRecord = { ...saved, revision: 2, text: "Hello " };
  await saveComposition(withSpace, { text: "Hello", mode: "agent", chips: [] });
  expect(gated.inner.manifest().composition?.text).toBe("Hello ");

  // Saving or clearing against the untrimmed base "Hello" must be refused.
  gated.hold();
  const saveResult = saveComposition(
    { ...saved, revision: 3, text: "Window 2 overwrite" },
    { text: "Hello", mode: "agent", chips: [] },
  );
  await vi.waitFor(() => expect(gated.waitingReads()).toBe(1));
  gated.release();
  expect(await saveResult).toEqual({
    status: "refused",
    stored: expect.objectContaining({ text: "Hello " }),
  });

  const clearResult = await saveComposition(null, {
    id: "spaces-draft",
    maxRevision: 4,
    expected: { text: "Hello", mode: "agent", chips: [] },
  });
  expect(clearResult).toEqual({
    status: "refused",
    stored: expect.objectContaining({ text: "Hello " }),
  });

  await clearCompositionIfUnchanged("spaces-draft", 4, {
    text: "Hello",
    mode: "agent",
    chips: [],
  });
  expect(gated.inner.manifest().composition?.text).toBe("Hello ");
});

it("keeps a second window's different lower-revision draft when submitting a higher-revision draft", async () => {
  const otherWindowDraft: CompositionRecord = {
    id: "shared-submit-draft",
    revision: 2,
    text: "Other window different draft",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_600,
  };
  const outbox = memoryHomeOutbox({ format: 1, revision: 1, launches: [], composition: otherWindowDraft });
  resetHomeLaunchesForTest(outbox);

  const committed = vi.fn();
  const launchId = submitHomeLaunch(
    {
      text: "This window submitted draft",
      mode: "agent",
      chips: [],
      compositionId: "shared-submit-draft",
      compositionRevision: 4,
    },
    committed,
  );
  await vi.waitFor(() => expect(committed).toHaveBeenCalledWith(launchId));
  await flushHomeLaunchWrites();

  expect(outbox.manifest().composition).toMatchObject({
    id: "shared-submit-draft",
    revision: 2,
    text: "Other window different draft",
  });
});

it("reports refused instead of saved when a write's extra callback replaces a waiting composition save", async () => {
  const gated = createGatedOutbox();
  resetHomeLaunchesForTest(gated.outbox);

  const committed = vi.fn();
  const launchId = submitHomeLaunch(
    {
      text: "Launch to restore",
      mode: "agent",
      chips: [],
      compositionId: "launch-comp",
      compositionRevision: 1,
    },
    committed,
  );
  await vi.waitFor(() => expect(committed).toHaveBeenCalledWith(launchId));
  await flushHomeLaunchWrites();

  const restoredDraft: CompositionRecord = {
    id: "restored-comp",
    revision: 2,
    text: "Restored from launch",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_700,
  };
  const waitingDraft: CompositionRecord = {
    id: "waiting-comp",
    revision: 1,
    text: "Waiting save overwritten by restore",
    mode: "agent",
    chips: [],
    updatedAt: 1_700_000_000_701,
  };

  gated.hold();
  const restorePromise = restoreLaunchToComposition(launchId, restoredDraft);
  await vi.waitFor(() => expect(gated.waitingReads()).toBe(1));

  // Queue a save while restoreLaunchToComposition's read is held; restore's extra replaces next.composition.
  const savePromise = saveComposition(waitingDraft, null);
  gated.release();

  expect(await restorePromise).toBe(true);
  expect(await savePromise).toEqual({
    status: "refused",
    stored: expect.objectContaining({ id: "restored-comp", text: "Restored from launch" }),
  });
  expect(gated.inner.manifest().composition).toMatchObject({
    id: "restored-comp",
    text: "Restored from launch",
  });
});
