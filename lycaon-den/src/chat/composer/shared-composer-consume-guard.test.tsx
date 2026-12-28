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
  holdLeaseClaim: undefined as Promise<void> | undefined,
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
        if (harness.holdLeaseClaim) {
          await harness.holdLeaseClaim;
        }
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
        emit(doc);
        return structuredClone(doc);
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
        emit(doc);
        return structuredClone(doc);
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
        if (harness.lostResponseOnce && clearCalls === 1) {
          throw new Error("lost ipc response");
        }
        emit(doc);
        if (harness.holdClearReturn) {
          await harness.holdClearReturn;
        }
        return { cleared: true, document: structuredClone(doc) };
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
  };
}

const TARGET = { projectId: "project-1", sessionId: "session-guard" };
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
  harness.holdLeaseClaim = undefined;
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
  harness.holdLeaseClaim = undefined;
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
    await new Promise((resolve) => setTimeout(resolve, 20));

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
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(onSend2).toHaveBeenCalledTimes(1);
    stopMirror();
  });

  it("does not adopt a peer same-text revision while prior lease claim is delayed before origin.ready settles", async () => {
    const bridge = installNativeBridge();
    const stopMirror = startComposerDocumentMirror();
    await Promise.resolve();

    await ensureComposerDocument(TARGET);
    const initialRev = sharedComposerDocument(TARGET)!.revision;

    // Hold our own lease claim while a peer publishes the exact same text at a higher revision.
    let releaseClaim!: () => void;
    harness.holdLeaseClaim = new Promise<void>((resolve) => {
      releaseClaim = resolve;
    });
    const claimPromise = acquireComposerDocumentLease(TARGET);
    await Promise.resolve();

    // Local draft has "same text", and origin is captured while claimPromise is still in flight.
    updateComposerDocumentDraft(TARGET, "same text");
    const origin = captureSubmittedComposerOrigin(TARGET);

    // Peer publishes the exact same text at a higher revision before our delayed claim completes.
    const peerSameText = bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "same text",
      [],
    );
    await Promise.resolve();

    // Release delayed claim; peer re-publishes same text after claim.
    releaseClaim();
    await claimPromise;
    const peerAfterClaim = bridge.peerPublish(
      TARGET.projectId,
      TARGET.sessionId,
      "peer-window-b",
      "same text",
      [],
    );
    await origin.ready;

    // Origin must NOT adopt peerAfterClaim.revision via draft-text equality.
    expect(origin.revision).toBeLessThan(peerAfterClaim.revision);
    expect(origin.revision).toBeGreaterThanOrEqual(initialRev);
    const cleared = await consumeComposerDocument(TARGET, origin);
    expect(cleared).toBe(false);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.revision).toBe(peerAfterClaim.revision);
    expect(bridge.getDoc(TARGET.projectId, TARGET.sessionId)?.draft).toBe("same text");
    expect(peerSameText.revision).toBeLessThan(peerAfterClaim.revision);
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
});
