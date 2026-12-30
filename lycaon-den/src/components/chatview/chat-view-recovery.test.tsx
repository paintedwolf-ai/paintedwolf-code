// @vitest-environment jsdom
import { createRoot, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Message, Project, RewindSessionResponse } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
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

      // Capabilities recover -> local retry completes without re-calling rewindSession.
      seedCapabilities(64);
      await recoveryApi.confirmRecovery();
      expect(rewindSession).toHaveBeenCalledTimes(1);
      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(recoveryApi.recoverTarget()).toBeNull();
      expect(recoveryApi.committedRecovery()).toBeNull();
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(1);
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
          sendWithStreamFollow: vi.fn(async () => true),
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
});
