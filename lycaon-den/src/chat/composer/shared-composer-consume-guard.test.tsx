// @vitest-environment jsdom
import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { getAppStateSnapshot, resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { parseComposerAttachmentDrafts } from "./composer-attachment-persistence.ts";
import { Composer } from "../../components/chatview/Composer.tsx";
import {
  composerDraftForSession,
  resetComposerDraftsForTests,
} from "./composer-drafts.ts";
import {
  pendingAttachmentsForSession,
  resetComposerAttachmentsForTests,
} from "./composer-attachment-store.ts";
import {
  acquireComposerDocumentLease,
  captureSubmittedComposerOrigin,
  consumeComposerDocument,
  ensureComposerDocument,
  flushComposerDocumentsToDisk,
  resetComposerDocumentStoreForTests,
  stageComposerMutation,
  startComposerDocumentMirror,
  updateComposerDocumentDraft,
} from "./composer-document-store.ts";
import {
  clearSharedComposerDocument,
  sharedComposerDocument,
  subscribeSharedComposerDocuments,
  type SharedComposerDocument,
} from "./shared-composer-document.ts";

const CLEAR_CONFLICT_MSG = "shared composer document changed before this clear was applied";

const harness = vi.hoisted(() => ({
  invoke: vi.fn(),
  native: true,
  listeners: new Map<string, Array<(event: { payload: unknown }) => void>>(),
  holdDraftFlush: undefined as Promise<void> | undefined,
  holdLeaseClaimReturn: undefined as Promise<void> | undefined,
  holdDraftPublishReturn: undefined as Promise<void> | undefined,
  holdClearReturn: undefined as Promise<void> | undefined,
  failClearOnce: false,
  alwaysFailClear: false,
  lostResponseOnce: false,
}));

vi.mock("@tauri-apps/api/core", () => ({ invoke: harness.invoke }));
vi.mock("../../platform/runtime.ts", () => ({ isTauriRuntime: () => harness.native }));
vi.mock("../../platform/windows/window-channel.ts", () => ({
  listenHostEvent: async (event: string, handler: (event: { payload: unknown }) => void) => {
    const list = harness.listeners.get(event) ?? [];
    list.push(handler);
    harness.listeners.set(event, list);
    return () => {
      const current = harness.listeners.get(event);
      if (!current) return;
      const idx = current.indexOf(handler);
      if (idx >= 0) current.splice(idx, 1);
    };
  },
}));
vi.mock("./composer-drafts.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./composer-drafts.ts")>();
  return {
    ...actual,
    flushComposerDraftsToDisk: async () => {
      if (harness.holdDraftFlush) {
        await harness.holdDraftFlush;
      }
      return actual.flushComposerDraftsToDisk();
    },
  };
});

/**
 * Mirrors src-tauri/src/app_state/shared_composer_documents.rs including
 * monotonic revisions and expected_revision CAS on clear_shared_composer_document.
 */
function installNativeBridge() {
  const docs = new Map<string, SharedComposerDocument>();
  let nextRev = 1;
  let clearCalls = 0;
  const removedAttachmentIds: string[] = [];

  const keyOf = (projectId: string, sessionId: string) => `${projectId}\0${sessionId}`;
  const emit = (doc: SharedComposerDocument) => {
    for (const handler of harness.listeners.get("shared-composer-document-changed") ?? []) {
      handler({ payload: structuredClone(doc) });
    }
  };

  harness.invoke.mockImplementation(async (cmd: string, args?: Record<string, unknown>) => {
    switch (cmd) {
      case "resolve_shared_composer_document": {
        const seed = (args as { seed: { projectId: string; sessionId: string; draft: string; attachments: SharedComposerDocument["attachments"] } }).seed;
        const k = keyOf(seed.projectId, seed.sessionId);
        let doc = docs.get(k);
        if (!doc) {
          doc = {
            projectId: seed.projectId,
            sessionId: seed.sessionId,
            draft: seed.draft,
            attachments: structuredClone(seed.attachments),
            revision: nextRev++,
          };
          docs.set(k, doc);
        }
        return structuredClone(doc);
      }
      case "acquire_shared_composer_document_lease": {
        const { seed, viewId } = args as {
          seed: { projectId: string; sessionId: string; draft: string; attachments: SharedComposerDocument["attachments"] };
          viewId: string;
        };
        const k = keyOf(seed.projectId, seed.sessionId);
        let doc = docs.get(k);
        if (!doc) {
          doc = {
            projectId: seed.projectId,
            sessionId: seed.sessionId,
            draft: seed.draft,
            attachments: structuredClone(seed.attachments),
            revision: nextRev++,
          };
          docs.set(k, doc);
        }
        if (doc.leaseClientId !== viewId) {
          doc.leaseClientId = viewId;
          doc.revision = nextRev++;
        }
        const ack = structuredClone(doc);
        emit(ack);
        if (harness.holdLeaseClaimReturn) {
          await harness.holdLeaseClaimReturn;
        }
        return ack;
      }
      case "update_shared_composer_document_draft": {
        const { projectId, sessionId, viewId, revision, draft } = args as {
          projectId: string;
          sessionId: string;
          viewId: string;
          revision: number;
          draft: string;
        };
        const doc = docs.get(keyOf(projectId, sessionId));
        if (!doc) throw new Error("shared composer document was not resolved");
        if (doc.leaseClientId !== viewId) throw new Error("shared composer draft is being edited in another window");
        if (doc.revision !== revision) throw new Error("shared composer document changed before this edit was applied");
        doc.draft = draft;
        doc.revision = nextRev++;
        const ack = structuredClone(doc);
        emit(ack);
        if (harness.holdDraftPublishReturn) {
          await harness.holdDraftPublishReturn;
        }
        return ack;
      }
      case "clear_shared_composer_document": {
        clearCalls += 1;
        if (harness.alwaysFailClear) {
          throw new Error("persistent ipc error");
        }
        if (harness.failClearOnce && clearCalls === 1) {
          throw new Error("transient ipc error");
        }
        const { projectId, sessionId, clearDraft, expectedRevision } = args as {
          projectId: string;
          sessionId: string;
          clearDraft: boolean;
          expectedRevision?: number;
        };
        const doc = docs.get(keyOf(projectId, sessionId));
        if (!doc) throw new Error("shared composer document was not resolved");
        if (expectedRevision !== undefined && doc.revision !== expectedRevision) {
          return { cleared: false, document: structuredClone(doc) };
        }
        doc.attachments = [];
        if (clearDraft) doc.draft = "";
        doc.revision = nextRev++;
        const ack = structuredClone(doc);
        if (harness.lostResponseOnce && clearCalls === 1) {
          throw new Error("lost ipc response");
        }
        emit(ack);
        if (harness.holdClearReturn) {
          await harness.holdClearReturn;
        }
        return { cleared: true, document: ack };
      }
      case "apply_shared_composer_document_mutation": {
        const { seed, attachments } = args as {
          seed: { projectId: string; sessionId: string; draft: string; attachments: SharedComposerDocument["attachments"] };
          attachments: SharedComposerDocument["attachments"];
        };
        const k = keyOf(seed.projectId, seed.sessionId);
        let doc = docs.get(k);
        if (!doc) {
          doc = {
            projectId: seed.projectId,
            sessionId: seed.sessionId,
            draft: seed.draft,
            attachments: structuredClone(seed.attachments),
            revision: nextRev++,
          };
          docs.set(k, doc);
        }
        doc.attachments = [...doc.attachments, ...structuredClone(attachments)];
        doc.revision = nextRev++;
        emit(doc);
        return structuredClone(doc);
      }
      case "remove_shared_composer_document_attachment": {
        const { projectId, sessionId, attachmentId } = args as {
          projectId: string;
          sessionId: string;
          attachmentId: string;
        };
        const doc = docs.get(keyOf(projectId, sessionId));
        if (!doc) throw new Error("shared composer document was not resolved");
        removedAttachmentIds.push(attachmentId);
        doc.attachments = doc.attachments.filter((attachment) => attachment.id !== attachmentId);
        doc.revision = nextRev++;
        const ack = structuredClone(doc);
        emit(ack);
        return ack;
      }
      case "read_app_state":
        return {};
      case "patch_app_state":
        return undefined;
      default:
        throw new Error(`unexpected invoke: ${cmd}`);
    }
  });

  return {
    getDoc: (projectId: string, sessionId: string) => docs.get(keyOf(projectId, sessionId)),
    peerPublish: (
      projectId: string,
      sessionId: string,
      peerViewId: string,
      draft: string,
      attachments: SharedComposerDocument["attachments"],
    ) => {
      const doc = docs.get(keyOf(projectId, sessionId));
      if (!doc) throw new Error("missing doc");
      doc.leaseClientId = peerViewId;
      doc.draft = draft;
      doc.attachments = structuredClone(attachments);
      doc.revision = nextRev++;
      emit(doc);
      return structuredClone(doc);
    },
    clearCalls: () => clearCalls,
    removedAttachmentIds: () => [...removedAttachmentIds],
  };
}

const TARGET = { projectId: "project-1", sessionId: "session-guard" };
const SENT_ATT = {
  kind: "path-file" as const,
  id: "att-sent-1",
  name: "sent.md",
  projectId: TARGET.projectId,
  rootId: "root-a",
  path: "docs/sent.md",
};
const NEW_LOCAL_ATT = {
  kind: "path-file" as const,
  id: "att-new-local-1",
  name: "followup.md",
  projectId: TARGET.projectId,
  rootId: "root-a",
  path: "docs/followup.md",
};
const PEER_ATT = {
  kind: "path-file" as const,
  id: "att-peer-1",
  name: "spec.md",
  projectId: TARGET.projectId,
  rootId: "root-a",
  path: "docs/spec.md",
};

beforeEach(() => {
  localStorage.clear();
  resetAppStateSnapshotForTests();
  harness.invoke.mockReset();
  harness.native = true;
  harness.listeners.clear();
  harness.holdDraftFlush = undefined;
  harness.holdLeaseClaimReturn = undefined;
  harness.holdDraftPublishReturn = undefined;
  harness.holdClearReturn = undefined;
  harness.failClearOnce = false;
  harness.alwaysFailClear = false;
  harness.lostResponseOnce = false;
  resetComposerAttachmentsForTests();
  resetComposerDraftsForTests();
  resetComposerDocumentStoreForTests();
});

afterEach(() => {
  harness.holdDraftFlush = undefined;
  harness.holdLeaseClaimReturn = undefined;
  harness.holdDraftPublishReturn = undefined;
  harness.holdClearReturn = undefined;
  harness.failClearOnce = false;
  harness.alwaysFailClear = false;
  harness.lostResponseOnce = false;
});

describe("revision-guarded shared composer consume", () => {
  it("reflects pending debounced edits in submitted revision and clears cleanly when unchanged", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    // Debounced edit has not published yet when prepareSubmittedComposerOrigin runs.
    updateComposerDocumentDraft(TARGET, "pending approval direction");

    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;
    expect(origin.draft).toBe("pending approval direction");
    expect(origin.revision).toBe(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("pending approval direction");

    const cleared = await consumeComposerDocument(TARGET, origin);
    expect(cleared).toBe(true);
    expect(bridge.clearCalls()).toBe(1);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("");
    expect(composerDraftForSession(TARGET.sessionId)).toBe("");
    stopMirror();
  });

  it("preserves peer draft, attachments, mirror, and revision without signal or persist on delayed-flush conflict", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    const observed: SharedComposerDocument[] = [];
    const unsubscribe = subscribeSharedComposerDocuments((doc) => observed.push(structuredClone(doc)));
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    updateComposerDocumentDraft(TARGET, "approved direction");
    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;

    let releaseFlush!: () => void;
    harness.holdDraftFlush = new Promise<void>((resolve) => {
      releaseFlush = resolve;
    });
    const consumePromise = consumeComposerDocument(TARGET, origin);
    await Promise.resolve();

    // Peer publishes later revision while draft flush is delayed.
    const peerDoc = bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "peer follow-up draft",
      [PEER_ATT],
    );
    await Promise.resolve();
    const observedCountAfterPeer = observed.length;

    releaseFlush();
    const cleared = await consumePromise;
    await Promise.resolve();

    expect(cleared).toBe(false);
    // No clear signal, no revision bump, and peer mirror/persistence remain intact.
    expect(bridge.clearCalls()).toBe(0);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision).toBe(peerDoc.revision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("peer follow-up draft");
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.attachments.map((a) => a.id)).toEqual(["att-peer-1"]);
    expect(sharedComposerDocument(TARGET)?.revision).toBe(peerDoc.revision);
    expect(composerDraftForSession(TARGET.sessionId)).toBe("peer follow-up draft");
    expect(pendingAttachmentsForSession(TARGET.sessionId).map((a) => a.id)).toEqual(["att-peer-1"]);
    expect(
      parseComposerAttachmentDrafts(getAppStateSnapshot().composerAttachments)[TARGET.sessionId]?.attachments.map((a) => a.id),
    ).toEqual(["att-peer-1"]);
    expect(observed.length).toBe(observedCountAfterPeer);
    unsubscribe();
    stopMirror();
  });

  it("refuses stale clear even when peer publishes a same-content later revision", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    updateComposerDocumentDraft(TARGET, "same text");
    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;

    // Peer publishes the exact same text at a higher revision.
    const sameContentPeer = bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "same text",
      [],
    );
    await Promise.resolve();

    const cleared = await consumeComposerDocument(TARGET, origin);
    expect(cleared).toBe(false);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision).toBe(sameContentPeer.revision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("same text");
    stopMirror();
  });

  it("never retargets retry to a refreshed revision after a lost response or transient error with peer edit", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    updateComposerDocumentDraft(TARGET, "first send");
    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;

    // Lost response: server actually cleared & bumped rev, then response dropped.
    harness.lostResponseOnce = true;
    const cleared = await consumeComposerDocument(TARGET, origin);
    expect(cleared).toBe(false);
    // Retry saw refreshed revision !== origin.revision and did NOT send a second clear.
    expect(bridge.clearCalls()).toBe(1);
    stopMirror();
  });

  it("retries with the same immutable expected revision when transient failure leaves document unchanged", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    updateComposerDocumentDraft(TARGET, "retryable clear");
    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;

    harness.failClearOnce = true;
    const cleared = await consumeComposerDocument(TARGET, origin);
    expect(cleared).toBe(true);
    expect(bridge.clearCalls()).toBe(2);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("");
    stopMirror();
  });

  it("aligns browser mode revision conflict and monotonic revisions across recreation", async () => {
    harness.native = false;
    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    updateComposerDocumentDraft(TARGET, "browser draft");
    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;

    // Advance browser document revision.
    updateComposerDocumentDraft(TARGET, "browser newer draft");
    const newer = captureSubmittedComposerOrigin(TARGET);
    await newer.ready;
    expect(newer.revision!).toBeGreaterThan(origin.revision!);

    // Stale expectedRevision throws conflict without mutating or bumping revision.
    await expect(
      clearSharedComposerDocument(TARGET, true, origin.revision),
    ).rejects.toThrow(CLEAR_CONFLICT_MSG);
    expect(sharedComposerDocument(TARGET)?.revision).toBe(newer.revision);
    expect(sharedComposerDocument(TARGET)?.draft).toBe("browser newer draft");

    // Matching expectedRevision clears cleanly.
    const cleared = await clearSharedComposerDocument(TARGET, true, newer.revision);
    expect(cleared.revision).toBeGreaterThan(newer.revision!);
    expect(cleared.draft).toBe("");
  });

  it("mounted Composer preserves peer draft on non-eager send conflict and never repeats onSend on cleanup failure", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);

    let resolveSend!: () => void;
    const onSend = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          resolveSend = resolve;
        }),
    );

    const { getByTestId } = render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={TARGET.projectId}
        sessionId={TARGET.sessionId}
        onSend={onSend}
      />
    ));

    const input = getByTestId("chat-composer") as HTMLTextAreaElement;
    fireEvent.input(input, { target: { value: "approve this plan" } });
    await waitFor(() => expect((getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(getByTestId("composer-send"));

    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(1));

    // Peer publishes a newer revision while non-eager send is awaiting resolution.
    bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "peer follow-up after approval",
      [PEER_ATT],
    );
    await Promise.resolve();

    resolveSend();
    await waitFor(() =>
      expect((getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false),
    );

    // Send was NOT repeated, and peer's newer draft & attachment remain preserved.
    expect(onSend).toHaveBeenCalledTimes(1);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("peer follow-up after approval");
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.attachments.map((a) => a.id)).toEqual(["att-peer-1"]);
    expect(composerDraftForSession(TARGET.sessionId)).toBe("peer follow-up after approval");

    // Cleanup failure on an unchanged non-eager send never repeats onSend.
    harness.alwaysFailClear = true;
    const onSend2 = vi.fn().mockResolvedValue(undefined);
    const secondTarget = { projectId: "project-1", sessionId: "session-cleanup-fail" };
    await ensureComposerDocument(secondTarget);
    await acquireComposerDocumentLease(secondTarget);
    const second = render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={secondTarget.projectId}
        sessionId={secondTarget.sessionId}
        onSend={onSend2}
      />
    ));
    const input2 = second.getAllByTestId("chat-composer").at(-1) as HTMLTextAreaElement;
    const send2 = second.getAllByTestId("composer-send").at(-1) as HTMLButtonElement;
    fireEvent.input(input2, { target: { value: "send once only" } });
    await waitFor(() => expect(send2.disabled).toBe(false));
    fireEvent.click(send2);

    await waitFor(() => expect(onSend2).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(bridge.clearCalls()).toBe(2));
    await waitFor(() => expect(send2.disabled).toBe(false));
    expect(onSend2).toHaveBeenCalledTimes(1);
    stopMirror();
  });

  it("does not adopt a peer same-text revision while prior lease claim IPC response is delayed before origin.ready settles", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    const initialRev = sharedComposerDocument(TARGET)!.revision;

    // Hold our own lease claim IPC return AFTER native commits.
    let releaseClaimReturn!: () => void;
    harness.holdLeaseClaimReturn = new Promise<void>((resolve) => {
      releaseClaimReturn = resolve;
    });
    const claimPromise = acquireComposerDocumentLease(TARGET);
    await waitFor(() =>
      expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)!.revision).toBeGreaterThan(initialRev),
    );
    const claimAckRevision = bridge.getDoc(TARGET.projectId, TARGET.sessionId)!.revision;

    // Local draft has "same text", and origin is captured while claimPromise IPC return is still held.
    updateComposerDocumentDraft(TARGET, "same text");
    const origin = captureSubmittedComposerOrigin(TARGET);

    // Peer publishes the exact same text at a higher revision through the listener BEFORE our claim IPC returns.
    const peerSameText = bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "same text",
      [],
    );
    await Promise.resolve();
    expect(peerSameText.revision).toBeGreaterThan(claimAckRevision);

    // Release delayed claim IPC return (no second peer publish needed).
    releaseClaimReturn();
    await claimPromise;
    await origin.ready;

    // Origin must bind to raw claimAckRevision and NEVER adopt peerSameText.revision from the monotonic cache.
    expect(sharedComposerDocument(TARGET)?.revision).toBe(peerSameText.revision);
    expect(origin.revision).toBe(claimAckRevision);
    const cleared = await consumeComposerDocument(TARGET, origin);
    expect(cleared).toBe(false);
    expect(bridge.clearCalls()).toBe(0);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision).toBe(peerSameText.revision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("same text");
    stopMirror();
  });

  it("preserves fresh local debounced draft and attachment added while clearSharedComposerDocument return is in flight", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    updateComposerDocumentDraft(TARGET, "submitted first message");
    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;

    // Hold clear_shared_composer_document return AFTER native commit.
    let releaseClearReturn!: () => void;
    harness.holdClearReturn = new Promise<void>((resolve) => {
      releaseClearReturn = resolve;
    });

    const consumePromise = consumeComposerDocument(TARGET, origin);
    // Wait until native clear has committed (clearCalls === 1) while IPC return is still held.
    await waitFor(() => expect(bridge.clearCalls()).toBe(1));
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("");

    // User types a fresh local debounced draft and stages a fresh attachment before clear response returns.
    updateComposerDocumentDraft(TARGET, "fresh second draft");
    const stageRes = await stageComposerMutation(TARGET, [PEER_ATT]);
    expect(stageRes.ok).toBe(true);

    // Deliver the held clear response: fresh local draft + attachment MUST survive.
    releaseClearReturn();
    const clearedLocal = await consumePromise;
    expect(clearedLocal).toBe(false);
    expect(composerDraftForSession(TARGET.sessionId)).toBe("fresh second draft");
    expect(pendingAttachmentsForSession(TARGET.sessionId).map((a) => a.id)).toEqual(["att-peer-1"]);
    expect(
      parseComposerAttachmentDrafts(getAppStateSnapshot().composerAttachments)[TARGET.sessionId]?.attachments.map((a) => a.id),
    ).toEqual(["att-peer-1"]);

    // Subsequent flush publishes the fresh local debounced draft cleanly to native.
    await flushComposerDocumentsToDisk();
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("fresh second draft");
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.attachments.map((a) => a.id)).toEqual(["att-peer-1"]);
    stopMirror();
  });

  it("distinguishes raw own ack revision from higher peer cache revision when IPC response returns out of order", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);

    // Delay the IPC response of our own draft publish AFTER native commits.
    let releaseDraftPublishReturn!: () => void;
    harness.holdDraftPublishReturn = new Promise<void>((resolve) => {
      releaseDraftPublishReturn = resolve;
    });

    updateComposerDocumentDraft(TARGET, "same text");
    const origin = captureSubmittedComposerOrigin(TARGET);

    // Wait until native has committed our own write while its IPC response is still held.
    await waitFor(() =>
      expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("same text"),
    );
    const ownAckRevision = bridge.getDoc(TARGET.projectId, TARGET.sessionId)!.revision;

    // Peer publishes a higher revision with the exact same text through the listener BEFORE our IPC response returns.
    const peerDoc = bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "same text",
      [],
    );
    await Promise.resolve();
    expect(peerDoc.revision).toBeGreaterThan(ownAckRevision);
    expect(sharedComposerDocument(TARGET)?.revision).toBe(peerDoc.revision);

    // Now release the older own IPC response.
    releaseDraftPublishReturn();
    await origin.ready;

    // Monotonic mirror stays at peer's higher revision, while origin binds strictly to our raw own ack revision.
    expect(sharedComposerDocument(TARGET)?.revision).toBe(peerDoc.revision);
    expect(origin.revision).toBe(ownAckRevision);

    // Consumption MUST refuse clearing the peer's newer revision.
    const cleared = await consumeComposerDocument(TARGET, origin);
    expect(cleared).toBe(false);
    expect(bridge.clearCalls()).toBe(0);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision).toBe(peerDoc.revision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("same text");
    stopMirror();
  });

  it("preserves identical local draft re-typed and fully flushed before delayed clear IPC response returns", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    updateComposerDocumentDraft(TARGET, "identical text");
    const origin = captureSubmittedComposerOrigin(TARGET);
    await origin.ready;

    // Hold clear_shared_composer_document IPC return AFTER native commits the clear.
    let releaseClearReturn!: () => void;
    harness.holdClearReturn = new Promise<void>((resolve) => {
      releaseClearReturn = resolve;
    });

    const consumePromise = consumeComposerDocument(TARGET, origin);
    await waitFor(() => expect(bridge.clearCalls()).toBe(1));
    const clearAckRevision = bridge.getDoc(TARGET.projectId, TARGET.sessionId)!.revision;
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("");

    // Before the clear IPC response returns, user types the exact same text locally AND flushes it to native.
    // Pending draft token returns to absent and mirror holds the newer revision.
    updateComposerDocumentDraft(TARGET, "identical text");
    await flushComposerDocumentsToDisk();
    const flushedNewRevision = bridge.getDoc(TARGET.projectId, TARGET.sessionId)!.revision;
    expect(flushedNewRevision).toBeGreaterThan(clearAckRevision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("identical text");
    expect(sharedComposerDocument(TARGET)?.revision).toBe(flushedNewRevision);

    // Release the older clear IPC response (ack revision < flushedNewRevision).
    releaseClearReturn();
    const clearedLocal = await consumePromise;

    // Must NOT wipe the newly flushed identical draft or regress the monotonic mirror.
    expect(clearedLocal).toBe(false);
    expect(sharedComposerDocument(TARGET)?.revision).toBe(flushedNewRevision);
    expect(composerDraftForSession(TARGET.sessionId)).toBe("identical text");
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision).toBe(flushedNewRevision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("identical text");
    stopMirror();
  });

  it("eager pending-send clear preserves peer text and files added while disk save is held", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    expect(await stageComposerMutation(TARGET, [SENT_ATT])).toEqual({ ok: true });

    const onSend = vi.fn((payload: { onPendingSend?: (destination: "transcript" | "queue") => void }) => {
      payload.onPendingSend?.("transcript");
      return Promise.resolve(undefined);
    });

    const { getByTestId } = render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={TARGET.projectId}
        sessionId={TARGET.sessionId}
        onSend={onSend}
      />
    ));

    const input = getByTestId("chat-composer") as HTMLTextAreaElement;
    fireEvent.input(input, { target: { value: "first eager message" } });
    await flushComposerDocumentsToDisk();
    await waitFor(() => expect((getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false));

    let releaseFlush!: () => void;
    harness.holdDraftFlush = new Promise<void>((resolve) => {
      releaseFlush = resolve;
    });

    fireEvent.click(getByTestId("composer-send"));
    // Screen clears immediately on pending send.
    expect(input.value).toBe("");
    expect(composerDraftForSession(TARGET.sessionId)).toBe("");
    expect(pendingAttachmentsForSession(TARGET.sessionId)).toEqual([]);

    // Another window adds text and a new file (keeping the prior file too) while disk save is held.
    const peerDoc = bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "peer text while saving",
      [SENT_ATT, PEER_ATT],
    );
    await Promise.resolve();

    releaseFlush();
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(1));
    for (let i = 0; i < 6; i += 1) await Promise.resolve();

    // Everything from another window stays untouched: neither clear nor attachment removal runs.
    expect(bridge.clearCalls()).toBe(0);
    expect(bridge.removedAttachmentIds()).toEqual([]);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision).toBe(peerDoc.revision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("peer text while saving");
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.attachments.map((a) => a.id)).toEqual([
      SENT_ATT.id,
      PEER_ATT.id,
    ]);
    expect(composerDraftForSession(TARGET.sessionId)).toBe("peer text while saving");
    expect(pendingAttachmentsForSession(TARGET.sessionId).map((a) => a.id)).toEqual([
      SENT_ATT.id,
      PEER_ATT.id,
    ]);
    stopMirror();
  });

  it("eager pending-send clear removes only sent attachments when the same window edits and adds a new file, and clears unchanged drafts once", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    await acquireComposerDocumentLease(TARGET);
    expect(await stageComposerMutation(TARGET, [SENT_ATT])).toEqual({ ok: true });

    const onSend = vi.fn((payload: { onPendingSend?: (destination: "transcript" | "queue") => void }) => {
      payload.onPendingSend?.("transcript");
      return Promise.resolve(undefined);
    });

    const { getByTestId } = render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={TARGET.projectId}
        sessionId={TARGET.sessionId}
        onSend={onSend}
      />
    ));

    const input = getByTestId("chat-composer") as HTMLTextAreaElement;
    fireEvent.input(input, { target: { value: "first same-window send" } });
    await flushComposerDocumentsToDisk();
    await waitFor(() => expect((getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false));

    let releaseFlush!: () => void;
    harness.holdDraftFlush = new Promise<void>((resolve) => {
      releaseFlush = resolve;
    });

    fireEvent.click(getByTestId("composer-send"));
    expect(input.value).toBe("");
    expect(pendingAttachmentsForSession(TARGET.sessionId)).toEqual([]);

    // User types new text and stages a new file in the same window while disk save is held.
    fireEvent.input(input, { target: { value: "follow-up in same window" } });
    expect(await stageComposerMutation(TARGET, [NEW_LOCAL_ATT])).toEqual({ ok: true });
    await waitFor(() =>
      expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("follow-up in same window"),
    );

    releaseFlush();
    await waitFor(() =>
      expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.attachments.map((a) => a.id)).toEqual([
        NEW_LOCAL_ATT.id,
      ]),
    );
    for (let i = 0; i < 6; i += 1) await Promise.resolve();

    expect(bridge.clearCalls()).toBe(0);
    expect(bridge.removedAttachmentIds()).toEqual([SENT_ATT.id]);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("follow-up in same window");
    expect(composerDraftForSession(TARGET.sessionId)).toBe("follow-up in same window");
    expect(pendingAttachmentsForSession(TARGET.sessionId).map((a) => a.id)).toEqual([
      NEW_LOCAL_ATT.id,
    ]);

    // Normal control: unchanged draft sent via eager pending-send callback is still cleared once.
    const controlTarget = { projectId: "project-1", sessionId: "session-eager-unchanged" };
    await ensureComposerDocument(controlTarget);
    await acquireComposerDocumentLease(controlTarget);
    const onControlSend = vi.fn((payload: { onPendingSend?: (destination: "transcript" | "queue") => void }) => {
      payload.onPendingSend?.("transcript");
      return Promise.resolve(undefined);
    });
    const control = render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={controlTarget.projectId}
        sessionId={controlTarget.sessionId}
        onSend={onControlSend}
      />
    ));
    const controlInput = control.getAllByTestId("chat-composer").at(-1) as HTMLTextAreaElement;
    const controlSend = control.getAllByTestId("composer-send").at(-1) as HTMLButtonElement;
    fireEvent.input(controlInput, { target: { value: "unchanged eager draft" } });
    await flushComposerDocumentsToDisk();
    await waitFor(() => expect(controlSend.disabled).toBe(false));
    fireEvent.click(controlSend);

    expect(controlInput.value).toBe("");
    await waitFor(() => expect(bridge.clearCalls()).toBe(1));
    expect(bridge.getDoc(controlTarget.projectId, controlTarget.sessionId)?.draft).toBe("");
    expect(composerDraftForSession(controlTarget.sessionId)).toBe("");
    stopMirror();
  });
});
