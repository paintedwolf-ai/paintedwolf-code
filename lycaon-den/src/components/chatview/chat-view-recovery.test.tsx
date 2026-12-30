// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { Message, Project, RewindSessionResponse } from "../../api/types.ts";
import {
  clearUnfinishedRewind,
  reconcileUnfinishedRewindsFromSnapshot,
  resetUnfinishedRewindsForTests,
  setUnfinishedRewind,
  syncUnfinishedRewindsFromSnapshot,
  unfinishedRewindForSession,
} from "../../chat/recovery/session-recovery.ts";
import { createAppStore } from "../../store/app-state.ts";
import {
  flushAppState,
  getAppStateSnapshot,
  resetAppStateSnapshotForTests,
  setAppStateSnapshot,
} from "../../store/app-state-snapshot.ts";
import { appStateStorageSliceKey } from "../../../shared/app-state-storage.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { setPreflightReport } from "../../platform/persistence/preflight-report.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  pendingAttachmentsForSession,
  resetComposerAttachmentsForTests,
} from "../../chat/composer/composer-attachment-store.ts";
import {
  composerDraftForSession,
  resetComposerDraftsForTests,
} from "../../chat/composer/composer-drafts.ts";
import {
  resetComposerDocumentStoreForTests,
  stageComposerMutation,
  updateComposerDocumentDraft,
} from "../../chat/composer/composer-document-store.ts";
import { resetSharedComposerDocumentsForTests } from "../../chat/composer/shared-composer-document.ts";
import { createShellChatActions } from "../shell/shell-chat-actions.ts";
import { createChatViewRecovery } from "./chat-view-recovery.ts";

const sharedHook = vi.hoisted(() => ({
  failSharedMutation: false,
  failSharedClear: false,
}));

vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/connection/app-connection.ts")>()),
  subscribeProjectEvents: vi.fn(),
}));

vi.mock("../../chat/session/session-transcript-hydrate.ts", () => ({
  applySessionTranscriptSnapshot: vi.fn(async () => undefined),
}));

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  isTauriRuntime: () => false,
}));

vi.mock("../../chat/composer/shared-composer-document.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../chat/composer/shared-composer-document.ts")>();
  return {
    ...actual,
    applySharedComposerMutation: async (
      ...args: Parameters<typeof actual.applySharedComposerMutation>
    ) => {
      if (sharedHook.failSharedMutation) {
        throw new Error("simulated shared document write failure");
      }
      return actual.applySharedComposerMutation(...args);
    },
    clearSharedComposerDocument: async (
      ...args: Parameters<typeof actual.clearSharedComposerDocument>
    ) => {
      if (sharedHook.failSharedClear) {
        throw new Error("simulated shared document clear failure");
      }
      return actual.clearSharedComposerDocument(...args);
    },
  };
});

const PROJECT_DIR = "/work/demo";
const PROJECT: Project = {
  id: "proj-1",
  name: "Demo",
  roots: [{ id: "root-1", path: PROJECT_DIR, label: "demo", is_primary: true, added_at: "2026-12-28T00:00:00Z", kind: "attached" }],
} as unknown as Project;

function userMsg(id: string, content: string): Message {
  return {
    id,
    role: "user",
    content,
    origin: "user",
    authority: "user",
    trust_tier: "trusted",
    created_at: "2026-12-28T00:00:00Z",
    ts: "2026-12-28T00:00:00Z",
  } as unknown as Message;
}

function pathPart(path: string, rootId = "root-1") {
  const filename = path.split("/").pop() ?? path;
  return {
    content:
      `\`\`\`attachment filename="${filename}" mime="text/plain" truncated="false"\n` +
      `PRIVATE_ATTACHMENT_SECRET_CONTENT\n\`\`\``,
    origin: "retrieval",
    authority: "none",
    trust_tier: "untrusted",
    source: path,
    path,
    root_id: rootId,
    media_type: "text/plain",
    reference_kind: "path_file",
  };
}

function rewindResponse(parts: unknown[], restoredPrompt = "Review this file"): RewindSessionResponse {
  return {
    restored_prompt: restoredPrompt,
    restored_content_parts: [
      { content: restoredPrompt, origin: "user", authority: "user", trust_tier: "trusted" },
      ...parts,
    ],
    restored_artifact_ids: [],
  } as unknown as RewindSessionResponse;
}

function seedCapabilities(maxReferences: number) {
  setPreflightReport({
    overall: "ok",
    probes: [],
    attachment_capabilities: {
      auto_attach_paste_bytes: 16 * 1024,
      max_inline_text_bytes: 64 * 1024,
      max_attachments: 8,
      max_references: maxReferences,
      max_images: 4,
      max_upload_bytes: 16 * 1024 * 1024,
      max_image_bytes: 4 * 1024 * 1024,
      max_body_bytes: 16 * 1024 * 1024,
      max_turn_bytes: 32 * 1024 * 1024,
      max_body_preview_bytes: 16 * 1024,
      max_large_text_preview_bytes: 8 * 1024,
      max_turn_preview_bytes: 32 * 1024,
      image_mime_types: ["image/png"],
      video_mime_types: ["video/webm"],
    },
  } as never);
}

describe("createChatViewRecovery end-to-end recovery contracts", () => {
  beforeEach(() => {
    sharedHook.failSharedMutation = false;
    sharedHook.failSharedClear = false;
    resetComposerDocumentStoreForTests();
    resetSharedComposerDocumentsForTests();
    resetComposerAttachmentsForTests();
    resetComposerDraftsForTests();
    seedCapabilities(64);
  });

  afterEach(() => {
    setLycaonClientForTest(null);
    resetUnfinishedRewindsForTests();
    resetAppStateSnapshotForTests();
    sharedHook.failSharedMutation = false;
    sharedHook.failSharedClear = false;
  });

  it("auto-retry with complete staging sends restored_prompt + structured references and consumes composer once", async () => {
    const sessionId = "sess-retry-ok";
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: sessionId, project_id: PROJECT.id, status: "idle" } as never);
    const fencedContent =
      "Review this\n\n```attachment filename=\"a.ts\" mime=\"text/plain\" truncated=\"false\"\nPRIVATE\n```";
    appStore.actions.installTranscriptBaseline(sessionId, [
      userMsg("m-ask-1", fencedContent),
    ], 0);
    flush();

    const sentRequests: Array<{ sessionId: string; body: Record<string, unknown> }> = [];
    const client = stubClient({
      previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-ok", issues: [] } as never)),
      rewindSession: vi.fn(async () => rewindResponse([pathPart("src/a.ts")], "Review this")),
      listSessionMessages: vi.fn(async () => []),
      getSession: vi.fn(async () => ({ id: sessionId, project_id: PROJECT.id, status: "idle" } as never)),
      sendPrompt: vi.fn(async (sid: string, body: Record<string, unknown>) => {
        sentRequests.push({ sessionId: sid, body });
        return { message_id: "m-new-1", operation_id: body.operation_id } as never;
      }),
    });
    setLycaonClientForTest(client);

    const recents = { recordSessionActivity: vi.fn(async () => undefined) } as never;
    const shellActions = createShellChatActions({
      appStore,
      recents,
      projects: { state: { projects: [PROJECT] } } as never,
      readyChat: () => ({ projectId: PROJECT.id, sessionId }),
      activeChat: () => ({ projectId: PROJECT.id, sessionId }),
      projectDirForChat: () => PROJECT_DIR,
      reportError: vi.fn(),
    });

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: async (payload) => {
            const result = await shellActions.sendPrompt(payload);
            return !(result === false || (typeof result === "object" && result !== null && result.consumed === "none"));
          },
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();

      // Outbound request uses prose restored_prompt + structured reference, never raw fenced content.
      expect(sentRequests).toHaveLength(1);
      expect(sentRequests[0]?.body.text).toBe("Review this");
      expect(sentRequests[0]?.body.references).toEqual([
        expect.objectContaining({ kind: "path-file", project_id: PROJECT.id, root_id: "root-1", path: "src/a.ts" }),
      ]);
      // Composer state is consumed cleanly after accepted send (no residual duplicate hazard).
      expect(composerDraftForSession(sessionId)).toBe("");
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(0);
    } finally {
      dispose();
    }
  });

  it("auto-retry with denied staging does NOT auto-send, shows safe recoverError, never re-previews, and retries locally", async () => {
    const sessionId = "sess-retry-deny";
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: sessionId, project_id: PROJECT.id, status: "idle" } as never);
    appStore.actions.installTranscriptBaseline(sessionId, [
      userMsg("m-ask-2", "Review this"),
    ], 0);
    flush();

    setPreflightReport(undefined);
    const previewSessionRewind = vi.fn(async () => ({ plan_digest: "digest-deny", issues: [] } as never));
    const rewindSession = vi.fn(async () => rewindResponse([pathPart("src/a.ts")], "Review this"));
    const sendPrompt = vi.fn();
    const client = stubClient({
      previewSessionRewind,
      rewindSession,
      listSessionMessages: vi.fn(async () => []),
      sendPrompt,
    });
    setLycaonClientForTest(client);

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();
      await Promise.resolve();

      expect(sendPrompt).not.toHaveBeenCalled();
      expect(recoveryApi.recoverTarget()).not.toBeNull();
      expect(recoveryApi.committedRecovery()).not.toBeNull();
      expect(recoveryApi.recoverError()).toBeTruthy();
      expect(recoveryApi.recoverError()).not.toContain("PRIVATE_ATTACHMENT_SECRET_CONTENT");
      // Preview was only called before host commit — never re-previewed after commit!
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);

      // Capabilities recover -> local retry completes without re-calling rewindSession and sends once.
      seedCapabilities(64);
      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.committedRecovery()).toBeNull();
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(0);
    } finally {
      dispose();
    }
  });

  it("edit dialog keeps error visible on post-host shared write refusal and retries locally without re-rewinding", async () => {
    const sessionId = "sess-edit-refuse";
    const appStore = createAppStore();
    sharedHook.failSharedMutation = true;

    const previewSessionRewind = vi.fn(async () => ({ plan_digest: "digest-edit", issues: [] } as never));
    const rewindSession = vi.fn(async () => rewindResponse([pathPart("src/a.ts")], "Review this"));
    const client = stubClient({
      previewSessionRewind,
      rewindSession,
      listSessionMessages: vi.fn(async () => []),
    });
    setLycaonClientForTest(client);

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.recovery.onEdit("m-1", "Review this");
      flush();
      await Promise.resolve();
      await Promise.resolve();

      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).not.toBeNull();
      expect(recoveryApi.committedRecovery()).not.toBeNull();
      expect(recoveryApi.recoverError()).toContain("attachments could not be restored");

      // Local retry succeeds once shared write recovers.
      sharedHook.failSharedMutation = false;
      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(1);
    } finally {
      dispose();
    }
  });

  it("auto-retry does NOT auto-send when a restored chip was dropped (removed root)", async () => {
    const sessionId = "sess-drop";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [
      userMsg("m-ask-drop", "Review this"),
    ], 0);
    flush();

    const sendWithStreamFollow = vi.fn(async () => true);
    const client = stubClient({
      previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-drop", issues: [] } as never)),
      rewindSession: vi.fn(async () => rewindResponse([pathPart("src/a.ts", "removed-root")], "Review this")),
      listSessionMessages: vi.fn(async () => []),
    });
    setLycaonClientForTest(client);

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(recoveryApi.recoverError()).toContain("1 attachment could not be restored");
      expect(recoveryApi.recoverError()).not.toContain("PRIVATE_ATTACHMENT_SECRET_CONTENT");
    } finally {
      dispose();
    }
  });

  it("post-commit listSessionMessages failure preserves operationId, never re-previews deleted anchor, and finishes locally", async () => {
    const sessionId = "sess-post-commit";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [
      userMsg("m-ask-pc", "Original ask"),
    ], 0);
    flush();

    const seenOpIds: string[] = [];
    let hostCommitted = false;
    let listCalls = 0;
    const previewSessionRewind = vi.fn(async () => {
      if (hostCommitted) throw new Error("anchor message not found");
      return { plan_digest: "digest-pc", issues: [] } as never;
    });
    const rewindSession = vi.fn(async (_sid: string, req: { operation_id: string }) => {
      seenOpIds.push(req.operation_id);
      hostCommitted = true;
      return rewindResponse([], "Original ask");
    });
    const listSessionMessages = vi.fn(async () => {
      listCalls += 1;
      if (listCalls === 1) throw new Error("transient transcript read failure");
      return [];
    });
    const sendWithStreamFollow = vi.fn(async () => true);

    setLycaonClientForTest(
      stubClient({ previewSessionRewind, rewindSession, listSessionMessages }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();
      await Promise.resolve();
      await Promise.resolve();

      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(seenOpIds).toHaveLength(1);
      expect(recoveryApi.recoverTarget()?.operationId).toBe(seenOpIds[0]);
      expect(recoveryApi.committedRecovery()).not.toBeNull();
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);

      // Local retry completes transcript refresh without re-calling rewindSession.
      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(listSessionMessages).toHaveBeenCalledTimes(2);
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("blocks auto-send when clearing old attachments fails on empty restoration, then completes on retry", async () => {
    const sessionId = "sess-clear-fail";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [
      userMsg("m-ask-cf", "Plain ask"),
    ], 0);
    flush();

    // Pre-stage an old attachment in the composer before rewind.
    const staged = await stageComposerMutation(
      { projectId: PROJECT.id, sessionId },
      [{ id: "old-chip-1", kind: "path-file", name: "old.ts", projectId: PROJECT.id, rootId: "root-1", path: "src/old.ts" }],
    );
    expect(staged.ok).toBe(true);
    expect(pendingAttachmentsForSession(sessionId)).toHaveLength(1);

    sharedHook.failSharedClear = true;
    const previewSessionRewind = vi.fn(async () => ({ plan_digest: "digest-cf", issues: [] } as never));
    const rewindSession = vi.fn(async () => rewindResponse([], "Plain ask"));
    const sendWithStreamFollow = vi.fn(async () => true);
    setLycaonClientForTest(
      stubClient({ previewSessionRewind, rewindSession, listSessionMessages: vi.fn(async () => []) }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-cf"));
      await recoveryApi.confirmRecovery();
      flush();

      // Failed clear reloaded old.ts -> restoration incomplete -> NO auto-send, visible error, no re-preview!
      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(1);
      expect(recoveryApi.committedRecovery()?.attachmentsCleared).toBe(false);
      expect(recoveryApi.recoverError()).toContain("prior attachments could not be cleared");
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);

      // Local retry once shared clear recovers -> clears old.ts, closes dialog, never re-calls rewindSession.
      sharedHook.failSharedClear = false;
      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(0);
      expect(recoveryApi.recoverTarget()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("preserves attachment identity and avoids duplication on local retry after post-commit failure", async () => {
    const sessionId = "sess-id-stable";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [
      userMsg("m-ask-id", "Review this"),
    ], 0);
    flush();

    let listCalls = 0;
    const rewindSession = vi.fn(async () => rewindResponse([pathPart("src/a.ts")], "Review this"));
    const listSessionMessages = vi.fn(async () => {
      listCalls += 1;
      if (listCalls === 1) throw new Error("transient list failure");
      return [];
    });
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-id", issues: [] } as never)),
        rewindSession,
        listSessionMessages,
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => false),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      const firstAttachments = pendingAttachmentsForSession(sessionId);
      expect(firstAttachments).toHaveLength(1);
      const originalId = firstAttachments[0]!.id;

      // Retry local completion (transcript refresh) -> exact same attachment ID, zero duplication.
      await recoveryApi.confirmRecovery();
      const afterAttachments = pendingAttachmentsForSession(sessionId);
      expect(afterAttachments).toHaveLength(1);
      expect(afterAttachments[0]!.id).toBe(originalId);
      expect(rewindSession).toHaveBeenCalledTimes(1);
    } finally {
      dispose();
    }
  });

  it("attachment-only visible ask with omitted restored_prompt retries with empty prose and structured reference", async () => {
    const sessionId = "sess-att-only";
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ id: sessionId, project_id: PROJECT.id, status: "idle" } as never);
    const rawFenced =
      '```attachment filename="a.ts" mime="text/plain" truncated="false"\nSYNTHETIC_DATA_ONLY\n```';
    appStore.actions.installTranscriptBaseline(sessionId, [
      {
        ...userMsg("m-ask-ao", rawFenced),
        content_parts: [pathPart("src/a.ts")],
      } as unknown as Message,
    ], 0);
    flush();

    const sentRequests: Array<{ sessionId: string; body: Record<string, unknown> }> = [];
    const client = stubClient({
      previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-ao", issues: [] } as never)),
      rewindSession: vi.fn(async () => ({
        // Go omitempty omits restored_prompt when authoritative user prose is empty.
        restored_content_parts: [pathPart("src/a.ts")],
        restored_artifact_ids: [],
      } as unknown as RewindSessionResponse)),
      listSessionMessages: vi.fn(async () => []),
      getSession: vi.fn(async () => ({ id: sessionId, project_id: PROJECT.id, status: "idle" } as never)),
      sendPrompt: vi.fn(async (sid: string, body: Record<string, unknown>) => {
        sentRequests.push({ sessionId: sid, body });
        return { message_id: "m-new-ao", operation_id: body.operation_id } as never;
      }),
    });
    setLycaonClientForTest(client);

    const recents = { recordSessionActivity: vi.fn(async () => undefined) } as never;
    const shellActions = createShellChatActions({
      appStore,
      recents,
      projects: { state: { projects: [PROJECT] } } as never,
      readyChat: () => ({ projectId: PROJECT.id, sessionId }),
      activeChat: () => ({ projectId: PROJECT.id, sessionId }),
      projectDirForChat: () => PROJECT_DIR,
      reportError: vi.fn(),
    });

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: async (payload) => {
            const result = await shellActions.sendPrompt(payload);
            return !(result === false || (typeof result === "object" && result !== null && result.consumed === "none"));
          },
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();

      expect(sentRequests).toHaveLength(1);
      expect(sentRequests[0]?.body.text).toBe("");
      expect(sentRequests[0]?.body.references).toEqual([
        expect.objectContaining({ kind: "path-file", project_id: PROJECT.id, root_id: "root-1", path: "src/a.ts" }),
      ]);
      expect(composerDraftForSession(sessionId)).toBe("");
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(0);
    } finally {
      dispose();
    }
  });

  it("retains the pending rewind across a lost host answer on the manual path and replays the same operation_id even if the anchor is gone", async () => {
    const sessionId = "sess-manual-lost-answer";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-ml", "Original ask")], 0);
    flush();

    let previewCalls = 0;
    const rewindCalls: Array<{ operation_id: string; message_id: string; plan_digest: string }> = [];
    const client = stubClient({
      previewSessionRewind: vi.fn(async () => {
        previewCalls += 1;
        if (previewCalls === 1) return { plan_digest: "digest-ml-1", files: [], issues: [], truncated_message_count: 1 } as never;
        throw new LycaonApiError("rewind point not found", 404, "rewind_anchor_not_found");
      }),
      rewindSession: vi.fn(async (_sid: string, req: { operation_id: string; message_id: string; plan_digest: string }) => {
        rewindCalls.push(req);
        if (rewindCalls.length === 1) {
          throw new TypeError("Failed to fetch");
        }
        return rewindResponse([], "Original ask");
      }),
      listSessionMessages: vi.fn(async () => []),
    });
    setLycaonClientForTest(client);

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.recovery.onRewind("m-ask-ml", "Original ask");
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-ml-1"));
      const originalOpId = recoveryApi.recoverTarget()!.operationId;

      await recoveryApi.confirmRecovery();
      expect(rewindCalls).toHaveLength(1);
      expect(recoveryApi.recoverTarget()?.operationId).toBe(originalOpId);
      expect(recoveryApi.canReplayRecovery()).toBe(true);
      expect(recoveryApi.recoverError()).toBeTruthy();

      // Even after an explicit preview refresh fails because the anchor is gone, replay stays available.
      recoveryApi.setRecoverPreviewRevision((n) => n + 1);
      await vi.waitFor(() => expect(previewCalls).toBe(2));
      expect(recoveryApi.recoverPreview()).toBeNull();
      expect(recoveryApi.canReplayRecovery()).toBe(true);

      await recoveryApi.confirmRecovery();
      expect(rewindCalls).toHaveLength(2);
      expect(rewindCalls[1]).toMatchObject({
        operation_id: originalOpId,
        message_id: "m-ask-ml",
        plan_digest: "digest-ml-1",
      });
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(composerDraftForSession(sessionId)).toBe("Original ask");
    } finally {
      dispose();
    }
  });

  it("retains the pending rewind across a lost host answer on the automatic path and replays the same operation_id", async () => {
    const sessionId = "sess-auto-lost-answer";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-al", "Automatic ask")], 0);
    flush();

    let previewCalls = 0;
    const rewindCalls: Array<{ operation_id: string; message_id: string; plan_digest: string }> = [];
    const client = stubClient({
      previewSessionRewind: vi.fn(async () => {
        previewCalls += 1;
        if (previewCalls === 1) return { plan_digest: "digest-al-1", files: [], issues: [], truncated_message_count: 1 } as never;
        throw new LycaonApiError("rewind point not found", 404, "rewind_anchor_not_found");
      }),
      rewindSession: vi.fn(async (_sid: string, req: { operation_id: string; message_id: string; plan_digest: string }) => {
        rewindCalls.push(req);
        if (rewindCalls.length === 1) {
          throw new TypeError("Failed to fetch");
        }
        return rewindResponse([], "Automatic ask");
      }),
      listSessionMessages: vi.fn(async () => []),
    });
    setLycaonClientForTest(client);

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    const sendWithStreamFollow = vi.fn(async () => true);
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();
      expect(rewindCalls).toHaveLength(1);
      const originalOpId = rewindCalls[0]!.operation_id;
      expect(recoveryApi.recoverTarget()?.operationId).toBe(originalOpId);
      expect(recoveryApi.canReplayRecovery()).toBe(true);
      expect(recoveryApi.recoverError()).toBeTruthy();
      expect(previewCalls).toBe(1);
      expect(sendWithStreamFollow).not.toHaveBeenCalled();

      await recoveryApi.confirmRecovery();
      expect(rewindCalls).toHaveLength(2);
      expect(rewindCalls[1]).toMatchObject({
        operation_id: originalOpId,
        message_id: "m-ask-al",
        plan_digest: "digest-al-1",
      });
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(sendWithStreamFollow).toHaveBeenCalledTimes(1);
      expect(sendWithStreamFollow).toHaveBeenCalledWith(expect.objectContaining({ text: "Automatic ask" }));
    } finally {
      dispose();
    }
  });

  it("preserves unfinished restore across chat switches, isolates the other chat, and restores the dialog on return", async () => {
    const sessionA = "sess-switch-a";
    const sessionB = "sess-switch-b";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionA, [userMsg("m-ask-sa", "Chat A ask")], 0);
    flush();

    let finishRewind!: (value: RewindSessionResponse) => void;
    let listCalls = 0;
    const rewindSession = vi.fn(
      () => new Promise<RewindSessionResponse>((resolve) => { finishRewind = resolve; }),
    );
    const listSessionMessages = vi.fn(async () => {
      listCalls += 1;
      if (listCalls === 1) throw new Error("transient transcript error");
      return [];
    });
    const client = stubClient({
      previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-sa", files: [], issues: [], truncated_message_count: 1 } as never)),
      rewindSession,
      listSessionMessages,
    });
    setLycaonClientForTest(client);

    const [activeSessionId, setActiveSessionId] = createSignal(sessionA);
    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          get sessionId() {
            return activeSessionId();
          },
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      const retryPromise = recoveryApi.rewindAndRetryLastAsk()!();
      await vi.waitFor(() => expect(finishRewind).toBeDefined());

      // Switch to chat B while chat A's rewind is still in flight.
      setActiveSessionId(sessionB);
      flush();
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.recoverError()).toBeNull();

      // Chat A's rewind settles with a post-commit transcript failure while chat B is shown.
      finishRewind(rewindResponse([], "Chat A ask"));
      await retryPromise;
      flush();

      // Nothing opens in chat B.
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.recoverError()).toBeNull();
      expect(recoveryApi.committedRecovery()).toBeNull();

      // Returning to chat A restores its dialog and message immediately, and confirm finishes locally.
      setActiveSessionId(sessionA);
      flush();
      expect(recoveryApi.recoverTarget()?.messageId).toBe("m-ask-sa");
      expect(recoveryApi.committedRecovery()).not.toBeNull();
      expect(recoveryApi.recoverError()).toContain("chat transcript could not be refreshed");

      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.committedRecovery()).toBeNull();
      expect(composerDraftForSession(sessionA)).toBe("");
    } finally {
      dispose();
    }
  });

  it("offers continue instead of retry when a restored attachment is permanently unavailable", async () => {
    const sessionId = "sess-gone-folder";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-gone", "Review removed")], 0);
    flush();

    const listSessionMessages = vi.fn(async () => []);
    const rewindSession = vi.fn(async () => rewindResponse([pathPart("src/gone.ts", "removed-root")], "Review removed"));
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-gone", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession,
        listSessionMessages,
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();
      expect(recoveryApi.committedRecovery()?.droppedCount).toBe(1);
      expect(recoveryApi.committedContinueOnly()).toBe(true);
      expect(recoveryApi.recoverError()).toContain("1 attachment could not be restored");
      expect(recoveryApi.recoverError()).toContain("Continue");

      // Confirming acknowledges and closes without retrying the host or repeating transcript reload.
      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(listSessionMessages).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.committedRecovery()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("opens the confirmation dialog with a replacement warning instead of auto-rewinding when the composer has unsent text", async () => {
    const sessionId = "sess-unsent-composer";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-uc", "Earlier ask")], 0);
    flush();

    updateComposerDocumentDraft({ projectId: PROJECT.id, sessionId }, "Unsent draft in progress");

    const rewindSession = vi.fn(async () => rewindResponse([], "Earlier ask"));
    const sendWithStreamFollow = vi.fn(async () => true);
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-uc", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession,
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();

      expect(rewindSession).not.toHaveBeenCalled();
      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(recoveryApi.recoverTarget()?.messageId).toBe("m-ask-uc");
      expect(recoveryApi.replacesUnsentComposer()).toBe(true);
      expect(composerDraftForSession(sessionId)).toBe("Unsent draft in progress");
    } finally {
      dispose();
    }
  });

  it("clears pending replay and fetches a fresh preview on definitive pre-commit rewind_plan_changed", async () => {
    const sessionId = "sess-plan-changed";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-pc2", "Ask")], 0);
    flush();

    let previewCalls = 0;
    const rewindCalls: Array<{ operation_id: string; plan_digest: string }> = [];
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => {
          previewCalls += 1;
          return {
            plan_digest: previewCalls === 1 ? "digest-stale" : "digest-fresh",
            files: [],
            issues: [],
            truncated_message_count: 1,
          } as never;
        }),
        rewindSession: vi.fn(async (_sid: string, req: { operation_id: string; plan_digest: string }) => {
          rewindCalls.push(req);
          if (rewindCalls.length === 1) {
            throw new LycaonApiError("the rewind plan changed; preview it again", 409, "rewind_plan_changed");
          }
          return rewindResponse([], "Ask");
        }),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.recovery.onRewind("m-ask-pc2", "Ask");
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-stale"));

      await recoveryApi.confirmRecovery();
      expect(rewindCalls).toHaveLength(1);
      expect(recoveryApi.canReplayRecovery()).toBe(false);
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-fresh"));

      await recoveryApi.confirmRecovery();
      expect(rewindCalls).toHaveLength(2);
      expect(rewindCalls[1]?.plan_digest).toBe("digest-fresh");
      expect(recoveryApi.recoverTarget()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("cancel clears a draft, but only closes pending_host and committed_local until explicitly discarded", async () => {
    const sessionDraft = "sess-cancel-draft";
    const sessionPending = "sess-cancel-pending";
    const sessionCommitted = "sess-cancel-committed";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionDraft, [userMsg("m-d", "Draft ask")], 0);
    appStore.actions.installTranscriptBaseline(sessionPending, [userMsg("m-p", "Pending ask")], 0);
    appStore.actions.installTranscriptBaseline(sessionCommitted, [userMsg("m-c", "Committed ask")], 0);
    flush();

    const client = stubClient({
      previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-cancel", files: [], issues: [], truncated_message_count: 1 } as never)),
      rewindSession: vi.fn(async (sid: string) => {
        if (sid === sessionPending) throw new TypeError("Failed to fetch");
        return rewindResponse([], "Committed ask");
      }),
      listSessionMessages: vi.fn(async () => { throw new Error("transcript unavailable"); }),
    });
    setLycaonClientForTest(client);

    const [activeSession, setActiveSession] = createSignal(sessionDraft);
    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          get sessionId() { return activeSession(); },
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      const api = recoveryApi;

      // 1. Draft phase: cancel deletes the record.
      api.recovery.onRewind("m-d", "Draft ask");
      await vi.waitFor(() => expect(api.recoverPreview()?.plan_digest).toBe("digest-cancel"));
      api.cancelRecovery();
      flush();
      expect(api.recoverTarget()).toBeNull();
      expect(api.hasUnfinishedRewind()).toBe(false);

      // 2. pending_host phase: cancel only closes the dialog; record stays until explicit discard.
      setActiveSession(sessionPending);
      flush();
      api.recovery.onRewind("m-p", "Pending ask");
      await vi.waitFor(() => expect(api.recoverPreview()?.plan_digest).toBe("digest-cancel"));
      const pendingOpId = api.recoverTarget()!.operationId;
      await api.confirmRecovery();
      flush();
      expect(api.canReplayRecovery()).toBe(true);

      api.cancelRecovery();
      flush();
      expect(api.recoverTarget()).toBeNull();
      expect(api.hasUnfinishedRewind()).toBe(true);
      expect(api.canReplayRecovery()).toBe(true);

      api.reopenRecovery();
      flush();
      expect(api.recoverTarget()?.operationId).toBe(pendingOpId);

      api.discardRecovery();
      flush();
      expect(api.recoverTarget()).toBeNull();
      expect(api.hasUnfinishedRewind()).toBe(false);
      expect(api.canReplayRecovery()).toBe(false);

      // 3. committed_local phase: cancel only closes the dialog; record stays until explicit discard.
      setActiveSession(sessionCommitted);
      flush();
      api.recovery.onRewind("m-c", "Committed ask");
      await vi.waitFor(() => expect(api.recoverPreview()?.plan_digest).toBe("digest-cancel"));
      await api.confirmRecovery();
      flush();
      expect(api.committedRecovery()).not.toBeNull();

      api.cancelRecovery();
      flush();
      expect(api.recoverTarget()).toBeNull();
      expect(api.hasUnfinishedRewind()).toBe(true);
      expect(api.committedRecovery()).not.toBeNull();

      api.reopenRecovery();
      flush();
      expect(api.recoverTarget()?.messageId).toBe("m-c");

      api.discardRecovery();
      flush();
      expect(api.recoverTarget()).toBeNull();
      expect(api.hasUnfinishedRewind()).toBe(false);
      expect(api.committedRecovery()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("blocks a second automatic click or row rewind after a lost answer when the transcript is already cut, sending only one operation_id", async () => {
    const sessionId = "sess-second-auto-cut";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [
      userMsg("m-ask-1", "Earlier ask"),
      userMsg("m-ask-2", "Latest ask"),
    ], 0);
    flush();

    const rewindCalls: Array<{ operation_id: string; message_id: string }> = [];
    const previewSessionRewind = vi.fn(async () => ({
      plan_digest: "digest-cut",
      files: [],
      issues: [],
      truncated_message_count: 1,
    } as never));
    const rewindSession = vi.fn(async (_sid: string, req: { operation_id: string; message_id: string }) => {
      rewindCalls.push(req);
      if (rewindCalls.length === 1) throw new TypeError("Failed to fetch");
      return rewindResponse([], "Latest ask");
    });
    setLycaonClientForTest(stubClient({ previewSessionRewind, rewindSession, listSessionMessages: vi.fn(async () => []) }));

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      expect(rewindCalls).toHaveLength(1);
      const originalOpId = rewindCalls[0]!.operation_id;

      // Host already cut m-ask-2 from the transcript, and the user closed the dialog.
      appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-1", "Earlier ask")], 0);
      recoveryApi.cancelRecovery();
      flush();
      expect(recoveryApi.recoverTarget()).toBeNull();

      // Second automatic click must reopen the unfinished rewind, not rewind m-ask-1.
      await recoveryApi.rewindAndRetryLastAsk()!();
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(rewindCalls).toHaveLength(1);
      expect(recoveryApi.recoverTarget()?.operationId).toBe(originalOpId);
      expect(recoveryApi.recoverTarget()?.messageId).toBe("m-ask-2");

      // Row action on m-ask-1 must also stay gated on the unfinished rewind.
      recoveryApi.cancelRecovery();
      recoveryApi.recovery.onRewind("m-ask-1", "Earlier ask");
      expect(recoveryApi.recoverTarget()?.operationId).toBe(originalOpId);
      expect(recoveryApi.recoverTarget()?.messageId).toBe("m-ask-2");

      // Confirming replays the one original operation_id.
      await recoveryApi.confirmRecovery();
      expect(new Set(rewindCalls.map((c) => c.operation_id)).size).toBe(1);
      expect(rewindCalls[1]).toMatchObject({ operation_id: originalOpId, message_id: "m-ask-2" });
    } finally {
      dispose();
    }
  });

  it("keeps a pre-commit refusal received while viewing another chat and shows it on return", async () => {
    const sessionA = "sess-refuse-a";
    const sessionB = "sess-refuse-b";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionA, [userMsg("m-ask-ra", "Ask A")], 0);
    flush();

    let rejectRewind!: (err: unknown) => void;
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-ra", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession: vi.fn(() => new Promise<RewindSessionResponse>((_resolve, reject) => { rejectRewind = reject; })),
      }),
    );

    const [activeSession, setActiveSession] = createSignal(sessionA);
    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          get sessionId() { return activeSession(); },
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.recovery.onRewind("m-ask-ra", "Ask A");
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-ra"));

      const confirmPromise = recoveryApi.confirmRecovery();
      await vi.waitFor(() => expect(rejectRewind).toBeDefined());

      setActiveSession(sessionB);
      flush();

      rejectRewind(new LycaonApiError("the rewind plan changed; preview it again", 409, "rewind_plan_changed"));
      await confirmPromise;
      flush();

      // Nothing opens in chat B.
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.recoverError()).toBeNull();

      // Returning to chat A shows the refusal dialog and reason.
      setActiveSession(sessionA);
      flush();
      expect(recoveryApi.recoverTarget()?.messageId).toBe("m-ask-ra");
      expect(recoveryApi.recoverError()).toContain("rewind plan changed");
    } finally {
      dispose();
    }
  });

  it("confirms and sends the restored ask when rewind-and-retry opened the dialog due to unsent composer text", async () => {
    const sessionId = "sess-unsent-confirm-send";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-ucs", "Earlier ask")], 0);
    flush();

    updateComposerDocumentDraft({ projectId: PROJECT.id, sessionId }, "Unsent text");

    const sendWithStreamFollow = vi.fn(async () => true);
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-ucs", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession: vi.fn(async () => rewindResponse([], "Earlier ask")),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-ucs"));
      expect(sendWithStreamFollow).not.toHaveBeenCalled();

      await recoveryApi.confirmRecovery();
      expect(sendWithStreamFollow).toHaveBeenCalledTimes(1);
      expect(sendWithStreamFollow).toHaveBeenCalledWith(expect.objectContaining({ text: "Earlier ask" }));
      expect(recoveryApi.recoverTarget()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("forbids discard while running, allows closing to the banner, and hides the banner once finished or discarded", async () => {
    const sessionId = "sess-running-close";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-run", "Running ask")], 0);
    flush();

    let resolveRewind!: (value: RewindSessionResponse) => void;
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-run", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession: vi.fn(() => new Promise<RewindSessionResponse>((resolve) => { resolveRewind = resolve; })),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.recovery.onRewind("m-run", "Running ask");
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-run"));
      expect(recoveryApi.showUnfinishedBanner()).toBe(false);

      const confirmPromise = recoveryApi.confirmRecovery();
      await vi.waitFor(() => expect(resolveRewind).toBeDefined());
      flush();

      expect(recoveryApi.recoverBusy()).toBe(true);
      // Discard is ignored while running.
      recoveryApi.discardRecovery();
      flush();
      expect(recoveryApi.hasUnfinishedRewind()).toBe(true);
      expect(recoveryApi.recoverTarget()).not.toBeNull();

      // Close works while running and shows the banner.
      recoveryApi.cancelRecovery();
      flush();
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.showUnfinishedBanner()).toBe(true);

      // Finishing clears the record and hides the banner.
      resolveRewind(rewindResponse([], "Running ask"));
      await confirmPromise;
      flush();
      expect(recoveryApi.showUnfinishedBanner()).toBe(false);
      expect(recoveryApi.hasUnfinishedRewind()).toBe(false);
      expect(recoveryApi.recoverTarget()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("ignores a late host rewind answer if the chat was deleted while running", async () => {
    const sessionId = "sess-deleted-running";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-del-run", "Deleted ask")], 0);
    flush();

    let resolveRewind!: (value: RewindSessionResponse) => void;
    const listSessionMessages = vi.fn(async () => []);
    const sendWithStreamFollow = vi.fn(async () => true);
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-del-run", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession: vi.fn(() => new Promise<RewindSessionResponse>((resolve) => { resolveRewind = resolve; })),
        listSessionMessages,
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      const retryPromise = recoveryApi.rewindAndRetryLastAsk()!();
      await vi.waitFor(() => expect(resolveRewind).toBeDefined());

      // Chat deleted while rewind is running.
      clearUnfinishedRewind(sessionId);
      flush();

      resolveRewind(rewindResponse([], "Deleted ask"));
      await retryPromise;
      flush();

      expect(unfinishedRewindForSession(sessionId)).toBeNull();
      expect(listSessionMessages).not.toHaveBeenCalled();
      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(composerDraftForSession(sessionId)).toBe("");
      expect(recoveryApi.recoverTarget()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("coalesces a double-click before preview arrives into one operation_id and one send", async () => {
    const sessionId = "sess-double-click";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-dc", "Double click ask")], 0);
    flush();

    let resolvePreview!: (value: unknown) => void;
    const previewSessionRewind = vi.fn(() => new Promise((resolve) => { resolvePreview = resolve; }));
    const rewindCalls: Array<{ operation_id: string }> = [];
    const rewindSession = vi.fn(async (_sid: string, req: { operation_id: string }) => {
      rewindCalls.push(req);
      return rewindResponse([], "Double click ask");
    });
    const sendWithStreamFollow = vi.fn(async () => true);
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: previewSessionRewind as never,
        rewindSession,
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      const first = recoveryApi.rewindAndRetryLastAsk()!();
      await vi.waitFor(() => expect(resolvePreview).toBeDefined());

      // Second click while preview is still in flight must NOT start a second preview or operation_id.
      const second = recoveryApi.rewindAndRetryLastAsk()!();
      await second;
      flush();
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverBusy()).toBe(true);
      expect(recoveryApi.recoverTarget()?.messageId).toBe("m-dc");

      resolvePreview({ plan_digest: "digest-dc", files: [], issues: [], truncated_message_count: 1 });
      await first;
      flush();

      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(rewindCalls).toHaveLength(1);
      expect(sendWithStreamFollow).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).toBeNull();
    } finally {
      dispose();
    }
  });

  it("persists unfinished rewind without message text, reloads <24h as non-running pending_host banner, replays same operation_id, and clears on complete/discard/delete", async () => {
    const sessionId = "sess-persist-fresh";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-pf", "SECRET_PROMPT_TEXT")], 0);
    flush();

    const rewindCalls: Array<{ operation_id: string; message_id: string; plan_digest: string }> = [];
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-pf", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession: vi.fn(async (_sid: string, req: { operation_id: string; message_id: string; plan_digest: string }) => {
          rewindCalls.push(req);
          if (rewindCalls.length === 1) throw new TypeError("Failed to fetch");
          return rewindResponse([], "SECRET_PROMPT_TEXT");
        }),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.recovery.onRewind("m-pf", "SECRET_PROMPT_TEXT");
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-pf"));
      const originalOpId = recoveryApi.recoverTarget()!.operationId;

      await recoveryApi.confirmRecovery();
      flush();

      // Persisted snapshot stores metadata without message text.
      const persisted = getAppStateSnapshot().unfinishedRewinds?.[sessionId];
      expect(persisted).toBeDefined();
      expect(persisted?.operationId).toBe(originalOpId);
      expect(persisted?.messageId).toBe("m-pf");
      expect(persisted?.planDigest).toBe("digest-pf");
      expect(typeof persisted?.savedAt).toBe("number");
      expect("text" in (persisted ?? {})).toBe(false);
      expect(JSON.stringify(persisted)).not.toContain("SECRET_PROMPT_TEXT");

      // Simulate app reload within 24h: never running, dialog closed, banner shown.
      resetUnfinishedRewindsForTests();
      syncUnfinishedRewindsFromSnapshot(persisted!.savedAt + 60_000);
      flush();

      const reloaded = unfinishedRewindForSession(sessionId);
      expect(reloaded?.phase).toBe("pending_host");
      expect(reloaded?.running).toBe(false);
      expect(reloaded?.dialogOpen).toBe(false);
      expect(reloaded?.target.operationId).toBe(originalOpId);
      expect(reloaded?.target.text).toBe("");
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.showUnfinishedBanner()).toBe(true);
      expect(recoveryApi.bannerKind()).toBe("unfinished");

      // Opening and confirming replays the same operation_id and restores text from host response.
      recoveryApi.reopenRecovery();
      flush();
      await recoveryApi.confirmRecovery();
      flush();

      expect(rewindCalls).toHaveLength(2);
      expect(rewindCalls[1]).toMatchObject({
        operation_id: originalOpId,
        message_id: "m-pf",
        plan_digest: "digest-pf",
      });
      expect(composerDraftForSession(sessionId)).toBe("SECRET_PROMPT_TEXT");
      expect(getAppStateSnapshot().unfinishedRewinds?.[sessionId]).toBeUndefined();

      // Also verify discard and chat delete clear the persisted entry.
      setAppStateSnapshot({
        ...getAppStateSnapshot(),
        unfinishedRewinds: {
          "s-disc": {
            projectId: PROJECT.id,
            sessionId: "s-disc",
            action: "rewind",
            messageId: "m-d1",
            operationId: "op-d1",
            planDigest: "dg-1",
            savedAt: Date.now(),
          },
          "s-del": {
            projectId: PROJECT.id,
            sessionId: "s-del",
            action: "rewind",
            messageId: "m-d2",
            operationId: "op-d2",
            planDigest: "dg-2",
            savedAt: Date.now(),
          },
        },
      });
      syncUnfinishedRewindsFromSnapshot();
      clearUnfinishedRewind("s-del");
      expect(getAppStateSnapshot().unfinishedRewinds?.["s-del"]).toBeUndefined();
      expect(getAppStateSnapshot().unfinishedRewinds?.["s-disc"]).toBeDefined();
    } finally {
      dispose();
    }
  });

  it("does not send rewindSession after reload when persisted record is >=24h old and reloads the chat instead", async () => {
    const sessionId = "sess-persist-expired";
    const appStore = createAppStore();
    const now = 1_800_000_000_000;
    const savedAt = now - 25 * 60 * 60 * 1000;

    const rewindSession = vi.fn();
    const listSessionMessages = vi.fn(async () => []);
    setLycaonClientForTest(stubClient({ rewindSession, listSessionMessages }));

    setAppStateSnapshot({
      ...getAppStateSnapshot(),
      unfinishedRewinds: {
        [sessionId]: {
          projectId: PROJECT.id,
          sessionId,
          action: "rewind",
          messageId: "m-old",
          operationId: "op-old",
          planDigest: "digest-old",
          savedAt,
        },
      },
    });
    syncUnfinishedRewindsFromSnapshot(now);

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      flush();
      expect(unfinishedRewindForSession(sessionId)?.phase).toBe("expired_after_reload");
      expect(unfinishedRewindForSession(sessionId)?.running).toBe(false);
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.expiredRecovery()).toBe(true);
      expect(recoveryApi.bannerKind()).toBe("expired");

      recoveryApi.reopenRecovery();
      flush();
      await recoveryApi.confirmRecovery();
      flush();

      expect(rewindSession).not.toHaveBeenCalled();
      expect(listSessionMessages).toHaveBeenCalledWith(sessionId);
      expect(unfinishedRewindForSession(sessionId)).toBeNull();
      expect(getAppStateSnapshot().unfinishedRewinds?.[sessionId]).toBeUndefined();
    } finally {
      dispose();
    }
  });

  it("reports running bannerKind (not unfinished) on the ordinary running path of rewind-and-retry", async () => {
    const sessionId = "sess-ordinary-running";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ord", "Ordinary ask")], 0);
    flush();

    let resolvePreview!: (value: unknown) => void;
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(() => new Promise((resolve) => { resolvePreview = resolve; })) as never,
        rewindSession: vi.fn(async () => rewindResponse([], "Ordinary ask")),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      const run = recoveryApi.rewindAndRetryLastAsk()!();
      await vi.waitFor(() => expect(resolvePreview).toBeDefined());
      flush();

      expect(recoveryApi.recoverBusy()).toBe(true);
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.bannerKind()).toBe("running");

      resolvePreview({ plan_digest: "digest-ord", files: [], issues: [], truncated_message_count: 1 });
      await run;
      flush();

      expect(recoveryApi.bannerKind()).toBe("none");
    } finally {
      dispose();
    }
  });

  it("two windows: window B never resurrects a rewind finished in window A and never deletes a rewind added by window A", async () => {
    localStorage.clear();
    const sliceKey = appStateStorageSliceKey("unfinishedRewinds");
    const entryX = {
      projectId: PROJECT.id,
      sessionId: "sess-win-x",
      action: "rewind" as const,
      messageId: "m-x",
      operationId: "op-x",
      planDigest: "dg-x",
      savedAt: 1_800_000_000_000,
    };
    const entryY = {
      projectId: PROJECT.id,
      sessionId: "sess-win-y",
      action: "rewind" as const,
      messageId: "m-y",
      operationId: "op-y",
      planDigest: "dg-y",
      savedAt: 1_800_000_001_000,
    };
    const entryZ = {
      projectId: PROJECT.id,
      sessionId: "sess-win-z",
      action: "rewind" as const,
      messageId: "m-z",
      operationId: "op-z",
      planDigest: "dg-z",
      savedAt: 1_800_000_002_000,
    };

    // Order 1: Window B boots with X on disk; Window A finishes X (removes X from disk);
    // Window B then records Y. Disk must contain ONLY Y (never resurrect X).
    localStorage.setItem(sliceKey, JSON.stringify({ "sess-win-x": entryX }));
    setAppStateSnapshot({ ...getAppStateSnapshot(), unfinishedRewinds: { "sess-win-x": entryX } });
    syncUnfinishedRewindsFromSnapshot(1_800_000_005_000);

    // Simulate Window A clearing X on disk while Window B is still open.
    localStorage.removeItem(sliceKey);

    setUnfinishedRewind({
      phase: "pending_host",
      projectId: PROJECT.id,
      sessionId: "sess-win-y",
      target: { action: "rewind", messageId: "m-y", text: "", operationId: "op-y" },
      planDigest: "dg-y",
      savedAt: entryY.savedAt,
      running: true,
      dialogOpen: false,
      error: null,
    });
    await flushAppState();

    const afterOrder1 = JSON.parse(localStorage.getItem(sliceKey) ?? "{}") as Record<string, unknown>;
    expect(afterOrder1["sess-win-x"]).toBeUndefined();
    expect(afterOrder1["sess-win-y"]).toMatchObject({ operationId: "op-y" });

    // Order 2: Window A adds Z on disk while Window B only knows about Y;
    // Window B then clears Y. Disk must keep Z (never delete A's new record).
    localStorage.setItem(sliceKey, JSON.stringify({ "sess-win-y": entryY, "sess-win-z": entryZ }));
    clearUnfinishedRewind("sess-win-y");
    await flushAppState();

    const afterOrder2 = JSON.parse(localStorage.getItem(sliceKey) ?? "{}") as Record<string, unknown>;
    expect(afterOrder2["sess-win-y"]).toBeUndefined();
    expect(afterOrder2["sess-win-z"]).toMatchObject({ operationId: "op-z" });

    // Cross-window sync: peer adds Z (becomes banner), peer removes Y (gone means gone),
    // but a rewind currently running in THIS window is not clobbered.
    setUnfinishedRewind({
      phase: "pending_host",
      projectId: PROJECT.id,
      sessionId: "sess-win-running",
      target: { action: "rewind", messageId: "m-run", text: "", operationId: "op-run" },
      planDigest: "dg-run",
      savedAt: 1_800_000_003_000,
      running: true,
      dialogOpen: false,
      error: null,
    });
    setUnfinishedRewind({
      phase: "pending_host",
      projectId: PROJECT.id,
      sessionId: "sess-win-stale",
      target: { action: "rewind", messageId: "m-stale", text: "", operationId: "op-stale" },
      planDigest: "dg-stale",
      savedAt: 1_800_000_003_000,
      running: false,
      dialogOpen: false,
      error: null,
    });
    setAppStateSnapshot({
      ...getAppStateSnapshot(),
      unfinishedRewinds: { "sess-win-z": entryZ },
    });
    reconcileUnfinishedRewindsFromSnapshot(1_800_000_005_000);
    expect(unfinishedRewindForSession("sess-win-stale")).toBeNull();
    expect(unfinishedRewindForSession("sess-win-z")).toMatchObject({
      phase: "pending_host",
      running: false,
      dialogOpen: false,
    });
    expect(unfinishedRewindForSession("sess-win-running")?.running).toBe(true);
    localStorage.clear();
  });

  it("expires a pending rewind at confirm time after 24 hours without an app restart", async () => {
    vi.useFakeTimers();
    const t0 = 1_800_000_000_000;
    vi.setSystemTime(t0);

    const sessionId = "sess-confirm-expire";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ce", "Old ask")], 0);
    flush();

    const rewindSession = vi.fn(async () => {
      throw new TypeError("Failed to fetch");
    });
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-ce", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession,
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.recovery.onRewind("m-ce", "Old ask");
      await vi.waitFor(() => expect(recoveryApi.recoverPreview()?.plan_digest).toBe("digest-ce"));
      await recoveryApi.confirmRecovery();
      flush();

      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(unfinishedRewindForSession(sessionId)?.phase).toBe("pending_host");

      // Advance 25 hours without any reload, then confirm again.
      vi.setSystemTime(t0 + 25 * 60 * 60 * 1000);
      await recoveryApi.confirmRecovery();
      flush();

      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(unfinishedRewindForSession(sessionId)?.phase).toBe("expired_after_reload");
      expect(recoveryApi.expiredRecovery()).toBe(true);
      expect(recoveryApi.recoverError()).toContain("message text cannot be brought back");
    } finally {
      dispose();
      vi.useRealTimers();
    }
  });

  it("treats a future savedAt timestamp as expired", () => {
    const now = 1_800_000_000_000;
    const sessionId = "sess-future-ts";
    setAppStateSnapshot({
      ...getAppStateSnapshot(),
      unfinishedRewinds: {
        [sessionId]: {
          projectId: PROJECT.id,
          sessionId,
          action: "rewind",
          messageId: "m-fut",
          operationId: "op-fut",
          planDigest: "digest-fut",
          savedAt: now + 60_000,
        },
      },
    });
    syncUnfinishedRewindsFromSnapshot(now);
    const rec = unfinishedRewindForSession(sessionId);
    expect(rec?.phase).toBe("expired_after_reload");
    expect(rec?.error).toContain("message text cannot be brought back");
  });

  it("restores text without auto-sending and reports an error when persisting record removal fails", async () => {
    localStorage.clear();
    const sessionId = "sess-remove-fail";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-rf", "Retry this prompt")], 0);
    flush();

    const sendWithStreamFollow = vi.fn(async () => true);
    let failStorageWrites = false;
    const origRemoveItem = localStorage.removeItem.bind(localStorage);
    const removeSpy = vi.spyOn(localStorage, "removeItem").mockImplementation((key: string) => {
      if (failStorageWrites && key === appStateStorageSliceKey("unfinishedRewinds")) {
        throw new Error("disk full");
      }
      return origRemoveItem(key);
    });

    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-rf", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession: vi.fn(async () => {
          // Make the removal flush fail after the host rewind commits.
          failStorageWrites = true;
          return rewindResponse([], "Retry this prompt");
        }),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();

      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(composerDraftForSession(sessionId)).toBe("Retry this prompt");
      expect(recoveryApi.recoverTarget()).not.toBeNull();
      expect(recoveryApi.recoverError()).toContain("disk full");
    } finally {
      removeSpy.mockRestore();
      dispose();
      localStorage.clear();
    }
  });

  it("uses clear reloaded/expired copy and does not report running bannerKind while an expired record reloads the chat", async () => {
    const now = 1_800_000_000_000;
    const freshId = "sess-copy-fresh";
    const expiredId = "sess-copy-expired";
    setAppStateSnapshot({
      ...getAppStateSnapshot(),
      unfinishedRewinds: {
        [freshId]: {
          projectId: PROJECT.id,
          sessionId: freshId,
          action: "rewind",
          messageId: "m-cf",
          operationId: "op-cf",
          planDigest: "dg-cf",
          savedAt: now - 60_000,
        },
        [expiredId]: {
          projectId: PROJECT.id,
          sessionId: expiredId,
          action: "rewind",
          messageId: "m-ce2",
          operationId: "op-ce2",
          planDigest: "dg-ce2",
          savedAt: now - 25 * 60 * 60 * 1000,
        },
      },
    });
    syncUnfinishedRewindsFromSnapshot(now);
    expect(unfinishedRewindForSession(freshId)?.error).toContain("if it has not happened yet");
    expect(unfinishedRewindForSession(expiredId)?.error).toContain("message text cannot be brought back");

    let resolveReload!: (value: unknown) => void;
    const appStore = createAppStore();
    setLycaonClientForTest(
      stubClient({
        listSessionMessages: vi.fn(() => new Promise((resolve) => { resolveReload = resolve; })) as never,
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId: expiredId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow: vi.fn(async () => true),
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      recoveryApi.reopenRecovery();
      flush();
      const reloading = recoveryApi.confirmRecovery();
      await vi.waitFor(() => expect(resolveReload).toBeDefined());
      recoveryApi.cancelRecovery();
      flush();

      expect(recoveryApi.bannerKind()).toBe("reloading");

      resolveReload([]);
      await reloading;
      flush();
      expect(recoveryApi.bannerKind()).toBe("none");
    } finally {
      dispose();
    }
  });

  it("drops auto-send when a peer window finishes the same running operation so the message is not sent twice", async () => {
    localStorage.clear();
    const sessionId = "sess-two-win-same-op";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-tw", "Send once only")], 0);
    flush();

    let resolveRewind!: (value: RewindSessionResponse) => void;
    const sendWithStreamFollow = vi.fn(async () => true);
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-tw", files: [], issues: [], truncated_message_count: 1 } as never)),
        rewindSession: vi.fn(() => new Promise<RewindSessionResponse>((resolve) => { resolveRewind = resolve; })),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(
        {
          appStore,
          projectId: PROJECT.id,
          sessionId,
          projectDir: PROJECT_DIR,
          projects: { state: { projects: [PROJECT] } },
        } as never,
        {
          chatLive: () => false,
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      const running = recoveryApi.rewindAndRetryLastAsk()!();
      await vi.waitFor(() => expect(resolveRewind).toBeDefined());
      flush();

      // Another window finishes the same operation and removes it from shared app state.
      const { unfinishedRewinds: _removed, ...rest } = getAppStateSnapshot();
      setAppStateSnapshot(rest);
      reconcileUnfinishedRewindsFromSnapshot();
      flush();

      // This window's in-flight rewind now completes: text is restored, NOT sent a second time.
      resolveRewind(rewindResponse([], "Send once only"));
      await running;
      flush();

      expect(composerDraftForSession(sessionId)).toBe("Send once only");
      expect(sendWithStreamFollow).not.toHaveBeenCalled();

      // Also verify the shared pending copy fits both reload and peer-window contexts.
      const now = 1_800_000_000_000;
      setAppStateSnapshot({
        ...getAppStateSnapshot(),
        unfinishedRewinds: {
          "sess-peer-copy": {
            projectId: PROJECT.id,
            sessionId: "sess-peer-copy",
            action: "rewind",
            messageId: "m-pc",
            operationId: "op-pc",
            planDigest: "dg-pc",
            savedAt: now - 5_000,
          },
        },
      });
      reconcileUnfinishedRewindsFromSnapshot(now);
      expect(unfinishedRewindForSession("sess-peer-copy")?.error).toContain(
        "A rewind of this chat was started and has not been finished here.",
      );
    } finally {
      dispose();
      localStorage.clear();
    }
  });
});
