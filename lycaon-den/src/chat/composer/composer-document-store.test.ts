// @vitest-environment jsdom
import { COMPOSER_DRAFTS_SESSION_CAP } from "../../../shared/app-state-types.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  pendingAttachmentsForSession,
  resetComposerAttachmentsForTests,
} from "./composer-attachment-store.ts";
import {
  composerDraftForSession,
  resetComposerDraftsForTests,
} from "./composer-drafts.ts";
import {
  acquireComposerDocumentLease,
  clearComposerDocumentAttachments,
  consumeComposerDocument,
  ensureComposerDocument,
  flushComposerDocumentsToDisk,
  protectComposerSelection,
  removeComposerDocumentAttachment,
  resetComposerDocumentStoreForTests,
  retireComposerDocumentForSession,
  stageComposerMutation,
  startComposerDocumentMirror,
  updateComposerDocumentDraft,
} from "./composer-document-store.ts";

import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import type { AttachmentUploadResponse } from "../../api/types.ts";
import { loadAppState } from "../../platform/persistence/app-state.ts";
import { publishSharedComposerDraft, sharedComposerDocument } from "./shared-composer-document.ts";
import { attachmentReceiptToPending } from "./composer-attachments.ts";

/** Accepts uploads while these tests exercise staging. */
function seedUploadHost(): void {
  setLycaonClientForTest(stubClient({
    uploadAttachment: async (_projectId: string, filename: string): Promise<AttachmentUploadResponse> => ({
      blob_id: "a".repeat(64),
      filename,
      mime: "text/plain",
      kind: "text",
      bytes: 16,
    }),
  }));
}


const sharedComposerBehavior = vi.hoisted(() => ({
  failPublish: false,
  failClear: false,
  nextMutation: undefined as Promise<void> | undefined,
  nextClear: undefined as Promise<void> | undefined,
}));

vi.mock("./shared-composer-document.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./shared-composer-document.ts")>();
  return {
    ...actual,
    applySharedComposerMutation: async (...args: Parameters<typeof actual.applySharedComposerMutation>) => {
      const wait = sharedComposerBehavior.nextMutation;
      sharedComposerBehavior.nextMutation = undefined;
      if (wait) await wait;
      return actual.applySharedComposerMutation(...args);
    },
    clearSharedComposerDocument: async (...args: Parameters<typeof actual.clearSharedComposerDocument>) => {
      const wait = sharedComposerBehavior.nextClear;
      sharedComposerBehavior.nextClear = undefined;
      if (wait) await wait;
      if (sharedComposerBehavior.failClear) {
        throw new Error("clear failed");
      }
      return actual.clearSharedComposerDocument(...args);
    },
    publishSharedComposerDraft: (...args: Parameters<typeof actual.publishSharedComposerDraft>) =>
      sharedComposerBehavior.failPublish
        ? Promise.reject(new Error("publish failed"))
        : actual.publishSharedComposerDraft(...args),
  };
});

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  isTauriRuntime: () => false,
}));

beforeEach(() => {
  localStorage.clear();
  resetAppStateSnapshotForTests();
  seedUploadHost();
  sharedComposerBehavior.failPublish = false;
  sharedComposerBehavior.failClear = false;
  sharedComposerBehavior.nextMutation = undefined;
  sharedComposerBehavior.nextClear = undefined;
  resetComposerAttachmentsForTests();
  resetComposerDraftsForTests();
  resetComposerDocumentStoreForTests();
});

afterEach(() => vi.useRealTimers());

describe("shared composer mutation boundary", () => {
  it.each(["local", "shared"])("refuses a mark after a %s draft change", async (changed) => {
    const target = { projectId: "project-1", sessionId: "session-a" };
    await ensureComposerDocument(target);
    await acquireComposerDocumentLease(target);
    const original = { draft: "original public note", sharedDraft: sharedComposerDocument(target)?.draft };
    updateComposerDocumentDraft(target, original.draft);
    if (changed === "local") {
      updateComposerDocumentDraft(target, "new public note");
    } else {
      await publishSharedComposerDraft(target, "new public note");
    }
    const attachment = {
      kind: "secret", id: "public-fixture", name: "sample", projectId: target.projectId,
      reference: "{{paintedwolf-secret:7b3e1234-abcd-4567-8901-23456789abcd}}",
      scope: "chat", shape: "6 characters", runeLength: 6,
    } as const;
    await expect(protectComposerSelection(target, original, "original note", attachment))
      .rejects.toThrow("The selected draft changed");
    await flushComposerDocumentsToDisk();
    expect(composerDraftForSession(target.sessionId)).toBe("new public note");
    expect(sharedComposerDocument(target)?.draft).toBe("new public note");
    expect(pendingAttachmentsForSession(target.sessionId)).toEqual([]);
  });

  it.each([0, 119, 299])("preserves every pending draft when closing after %i ms", async (delay) => {
    vi.useFakeTimers();
    const destinations = [
      { projectId: "project-1", sessionId: "session-a" },
      { projectId: "project-2", sessionId: "session-b" },
    ] as const;
    for (const destination of destinations) {
      await ensureComposerDocument(destination);
      await acquireComposerDocumentLease(destination);
      updateComposerDocumentDraft(destination, `Draft ${destination.sessionId} — café 🌱`);
    }
    await vi.advanceTimersByTimeAsync(delay);
    await flushComposerDocumentsToDisk();
    const restored = await loadAppState();
    for (const destination of destinations) {
      const expected = `Draft ${destination.sessionId} — café 🌱`;
      expect(restored.composerDrafts?.[destination.sessionId]).toBe(expected);
      expect(sharedComposerDocument(destination)?.draft).toBe(expected);
    }
    updateComposerDocumentDraft(destinations[0], "");
    await flushComposerDocumentsToDisk();
    expect((await loadAppState()).composerDrafts?.["session-a"]).toBeUndefined();
    expect(sharedComposerDocument(destinations[0])?.draft).toBe("");
  });

  it("blocks close on an unacknowledged draft and permits retry without losing local text", async () => {
    vi.useFakeTimers();
    const destination = { projectId: "project-1", sessionId: "session-2" };
    await ensureComposerDocument(destination);
    await acquireComposerDocumentLease(destination);
    updateComposerDocumentDraft(destination, "Keep this locally");
    sharedComposerBehavior.failPublish = true;
    await expect(flushComposerDocumentsToDisk()).rejects.toThrow("Could not preserve");
    expect((await loadAppState()).composerDrafts?.["session-2"]).toBe("Keep this locally");
    sharedComposerBehavior.failPublish = false;
    await flushComposerDocumentsToDisk();
    expect(sharedComposerDocument(destination)?.draft).toBe("Keep this locally");
  });

  it("keeps typing that starts while the document resolves", async () => {
    const destination = { projectId: "project-1", sessionId: "session-2" };
    const resolving = ensureComposerDocument(destination);
    updateComposerDocumentDraft(destination, "Started immediately");

    await resolving;

    expect(composerDraftForSession("session-2")).toBe("Started immediately");
  });

  it("stages an attachment and prefill in the same inactive chat", async () => {
    const result = await stageComposerMutation(
      { projectId: "project-1", sessionId: "session-2" },
      [
        {
          id: "attachment-1",
          kind: "path-file",
          projectId: "project-1",
          rootId: "root-1",
          path: "src/main.ts",
          name: "main.ts",
        },
      ],
      "Explain this.",
    );

    expect(result).toEqual({ ok: true, draftPrefillApplied: true });
    expect(pendingAttachmentsForSession("session-2")).toHaveLength(1);
    expect(composerDraftForSession("session-2")).toBe("Explain this.");
  });

  it("stages a repeated upload if the preceding write fails", async () => {
    const destination = { projectId: "project-1", sessionId: "session-2" };
    const receipt = {
      blob_id: "a".repeat(64),
      filename: "note.txt",
      mime: "text/plain",
      kind: "text",
      bytes: 4,
    } satisfies AttachmentUploadResponse;
    let refuseFirst!: (error: Error) => void;
    sharedComposerBehavior.nextMutation = new Promise((_, reject) => { refuseFirst = reject; });
    const first = stageComposerMutation(destination, [attachmentReceiptToPending(receipt)]);
    const repeated = attachmentReceiptToPending(receipt);
    const second = stageComposerMutation(destination, [repeated]);
    refuseFirst(new Error("first write failed"));
    expect((await first).ok).toBe(false);
    expect(await second).toEqual({ ok: true });
    expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([repeated]);
  });

  it("rejects a reference whose project differs from the destination", async () => {
    const result = await stageComposerMutation(
      { projectId: "project-2", sessionId: "session-2" },
      [
        {
          id: "attachment-1",
          kind: "artifact",
          projectId: "project-1",
          artifactId: "artifact-1",
          name: "Result",
        },
      ],
    );

    expect(result).toEqual({
      ok: false,
      reason: "Choose a chat in the same project as this reference.",
    });
    expect(pendingAttachmentsForSession("session-2")).toHaveLength(0);
  });

  it("does not let an attachment revision erase a pending editor draft", async () => {
    vi.useFakeTimers();
    const destination = { projectId: "project-1", sessionId: "session-2" };
    await ensureComposerDocument(destination);
    const leased = await acquireComposerDocumentLease(destination);
    expect(leased.leaseClientId).toBe("main");
    updateComposerDocumentDraft(destination, "Still typing");

    await stageComposerMutation(destination, [
      {
        id: "attachment-1",
        kind: "path-file",
        projectId: "project-1",
        rootId: "root-1",
        path: "README.md",
        name: "README.md",
      },
    ]);

    expect(composerDraftForSession("session-2")).toBe("Still typing");
    await vi.runAllTimersAsync();
    expect(composerDraftForSession("session-2")).toBe("Still typing");
  });

  it("keeps the local draft after transient publish failures", async () => {
    vi.useFakeTimers();
    const destination = { projectId: "project-1", sessionId: "session-2" };
    await ensureComposerDocument(destination);
    await acquireComposerDocumentLease(destination);
    sharedComposerBehavior.failPublish = true;

    updateComposerDocumentDraft(destination, "Keep this locally");
    await vi.runAllTimersAsync();

    expect(composerDraftForSession("session-2")).toBe("Keep this locally");
  });

  it("cancels a delayed draft publish when send consumes the document", async () => {
    vi.useFakeTimers();
    const destination = { projectId: "project-1", sessionId: "session-2" };
    await ensureComposerDocument(destination);
    await acquireComposerDocumentLease(destination);
    updateComposerDocumentDraft(destination, "Already sent");

    await consumeComposerDocument(destination);
    await vi.runAllTimersAsync();

    expect(composerDraftForSession("session-2")).toBe("");
  });

  it("reports draftPrefillApplied false when the composer already has a draft", async () => {
    const destination = { projectId: "project-1", sessionId: "session-occupied" };
    await ensureComposerDocument(destination);
    await acquireComposerDocumentLease(destination);
    updateComposerDocumentDraft(destination, "Existing user draft");

    const result = await stageComposerMutation(destination, [], "Proposed prefill");
    expect(result).toEqual({ ok: true, draftPrefillApplied: false });
    expect(composerDraftForSession(destination.sessionId)).toBe("Existing user draft");
  });

  it("reports draftPrefillApplied false and preserves newer input when a prefill resolves late", async () => {
    const destination = { projectId: "project-1", sessionId: "session-late-prefill" };
    let resolveMutation!: () => void;
    sharedComposerBehavior.nextMutation = new Promise<void>((resolve) => { resolveMutation = resolve; });

    const pending = stageComposerMutation(destination, [], "Stale prefill");
    await Promise.resolve();

    updateComposerDocumentDraft(destination, "Newer user draft");
    resolveMutation();

    const result = await pending;
    expect(result).toEqual({ ok: true, draftPrefillApplied: false });
    expect(composerDraftForSession(destination.sessionId)).toBe("Newer user draft");
  });

  it("flushes a pending clear before staging a prefill and keeps the prefill after timers run", async () => {
    vi.useFakeTimers();
    const destination = { projectId: "project-1", sessionId: "session-pending-clear" };
    await ensureComposerDocument(destination);
    await acquireComposerDocumentLease(destination);
    updateComposerDocumentDraft(destination, "Previous draft");
    await vi.runAllTimersAsync();
    expect(sharedComposerDocument(destination)?.draft).toBe("Previous draft");

    // Clear locally (debounced), then immediately stage prefill + attachment before debounce fires.
    updateComposerDocumentDraft(destination, "");
    const added = {
      id: "att-clear-prefill",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "root-1",
      path: "src/d.ts",
      name: "d.ts",
    };
    const result = await stageComposerMutation(destination, [added], "Fresh prefill");
    expect(result).toEqual({ ok: true, draftPrefillApplied: true });
    expect(composerDraftForSession(destination.sessionId)).toBe("Fresh prefill");
    expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([added]);

    await vi.runAllTimersAsync();
    expect(composerDraftForSession(destination.sessionId)).toBe("Fresh prefill");
    expect(sharedComposerDocument(destination)?.draft).toBe("Fresh prefill");
  });

  it("reports draftPrefillApplied false when a user makes a same-value edit while staging is in flight", async () => {
    const destination = { projectId: "project-1", sessionId: "session-same-value-prefill" };
    let resolveMutation!: () => void;
    sharedComposerBehavior.nextMutation = new Promise<void>((resolve) => { resolveMutation = resolve; });

    const pending = stageComposerMutation(destination, [], "Same text");
    await Promise.resolve();

    updateComposerDocumentDraft(destination, "Same text");
    resolveMutation();

    const result = await pending;
    expect(result).toEqual({ ok: true, draftPrefillApplied: false });
    expect(composerDraftForSession(destination.sessionId)).toBe("Same text");
  });

  it("reverts only failed mutation additions and preserves newer edits including same-value edits", async () => {
    const destination = { projectId: "project-1", sessionId: "session-rollback" };
    await ensureComposerDocument(destination);
    await acquireComposerDocumentLease(destination);
    const existing = {
      id: "att-existing",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "root-1",
      path: "src/a.ts",
      name: "a.ts",
    };
    const added = {
      id: "att-added",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "root-1",
      path: "src/b.ts",
      name: "b.ts",
    };
    expect(await stageComposerMutation(destination, [existing])).toEqual({ ok: true });

    let rejectMutation!: (error: Error) => void;
    sharedComposerBehavior.nextMutation = new Promise((_, reject) => { rejectMutation = reject; });
    const pending = stageComposerMutation(destination, [added], "Prefilled prompt");
    await Promise.resolve();

    // User concurrently takes ownership of the draft with the exact same text value, and removes the prior attachment.
    updateComposerDocumentDraft(destination, "Prefilled prompt");
    await removeComposerDocumentAttachment(destination, existing.id);

    rejectMutation(new Error("shared write failed"));
    expect((await pending).ok).toBe(false);

    // Only `added` is reverted; user's removal of `existing` and same-value newer draft edit are preserved.
    expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([]);
    expect(composerDraftForSession(destination.sessionId)).toBe("Prefilled prompt");
  });

  it("does not roll back committed attachments when post-commit persistence fails", async () => {
    const destination = { projectId: "project-1", sessionId: "session-post-commit" };
    const added = {
      id: "att-committed",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "root-1",
      path: "src/c.ts",
      name: "c.ts",
    };
    const setItemSpy = vi.spyOn(localStorage, "setItem").mockImplementation(() => {
      throw new Error("disk full");
    });
    try {
      const result = await stageComposerMutation(destination, [added], "Keep committed");
      expect(result).toEqual({ ok: true, draftPrefillApplied: true });
      expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([added]);
      expect(sharedComposerDocument(destination)?.attachments).toEqual([added]);
      expect(composerDraftForSession(destination.sessionId)).toBe("Keep committed");
    } finally {
      setItemSpy.mockRestore();
    }
  });

  it("cancels evicted pending writes beyond the draft cap and reads back retained shared state", async () => {
    vi.useFakeTimers();
    const first = { projectId: "project-1", sessionId: "sess-0" };
    await ensureComposerDocument(first);
    await acquireComposerDocumentLease(first);
    updateComposerDocumentDraft(first, "retained published");
    await vi.runAllTimersAsync();
    expect(sharedComposerDocument(first)?.draft).toBe("retained published");

    // Queue an unacknowledged edit on sess-0, then edit COMPOSER_DRAFTS_SESSION_CAP newer sessions before debounce fires.
    updateComposerDocumentDraft(first, "pending evicted");
    for (let i = 1; i <= COMPOSER_DRAFTS_SESSION_CAP; i += 1) {
      const dest = { projectId: "project-1", sessionId: `sess-${i}` };
      updateComposerDocumentDraft(dest, `draft-${i}`);
    }

    // sess-0 was evicted from the bounded local cache; advancing timers must NOT publish the evicted pending write.
    expect(composerDraftForSession(first.sessionId)).toBe("");
    await vi.runAllTimersAsync();
    expect(sharedComposerDocument(first)?.draft).toBe("retained published");
    expect(composerDraftForSession("sess-1")).toBe("draft-1");

    // Returning to sess-0 reads back its retained published shared draft into the bounded cache.
    await ensureComposerDocument(first);
    expect(composerDraftForSession(first.sessionId)).toBe("retained published");
    expect(composerDraftForSession("sess-1")).toBe("");
  });

  it("cancels pending debounced writes on mirror disposal", async () => {
    vi.useFakeTimers();
    const stop = startComposerDocumentMirror();
    const destination = { projectId: "project-1", sessionId: "session-dispose" };
    await ensureComposerDocument(destination);
    await acquireComposerDocumentLease(destination);
    updateComposerDocumentDraft(destination, "unsent before dispose");

    stop();
    await vi.runAllTimersAsync();
    expect(sharedComposerDocument(destination)?.draft).toBe("");
  });

  it("returns false when a chat is retired while clearing attachments", async () => {
    const destination = { projectId: "project-1", sessionId: "session-clear-retired" };
    const attachment = {
      id: "att-clear-retired",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "root-1",
      path: "src/e.ts",
      name: "e.ts",
    };
    expect(await stageComposerMutation(destination, [attachment], "Draft before delete")).toEqual({
      ok: true,
      draftPrefillApplied: true,
    });

    let resolveClear!: () => void;
    sharedComposerBehavior.nextClear = new Promise<void>((resolve) => { resolveClear = resolve; });
    const clearing = clearComposerDocumentAttachments(destination);
    await Promise.resolve();

    retireComposerDocumentForSession(destination);
    resolveClear();

    expect(await clearing).toBe(false);
    expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([]);
    expect(composerDraftForSession(destination.sessionId)).toBe("");
  });

  it("returns true from clearComposerDocumentAttachments only after the save succeeds", async () => {
    const destination = { projectId: "project-1", sessionId: "session-clear-save" };
    const attachment = {
      id: "att-clear-save",
      kind: "path-file" as const,
      projectId: "project-1",
      rootId: "root-1",
      path: "src/f.ts",
      name: "f.ts",
    };
    expect(await stageComposerMutation(destination, [attachment])).toEqual({ ok: true });

    sharedComposerBehavior.failClear = true;
    expect(await clearComposerDocumentAttachments(destination)).toBe(false);
    expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([attachment]);

    sharedComposerBehavior.failClear = false;
    expect(await clearComposerDocumentAttachments(destination)).toBe(true);
    expect(pendingAttachmentsForSession(destination.sessionId)).toEqual([]);
  });
});
