// @vitest-environment jsdom
import { createRoot, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Message, Project, RewindSessionResponse } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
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
import { resetUnfinishedRewindsForTests } from "../../chat/recovery/session-recovery.ts";
import { createChatViewRecovery } from "./chat-view-recovery.ts";

const docHooks = vi.hoisted(() => ({
  failSharedMutation: false,
  throwStageMutation: false,
  onReplaceDraftStart: null as null | (() => Promise<void>),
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
      if (docHooks.failSharedMutation) {
        throw new Error("simulated shared document write failure");
      }
      return actual.applySharedComposerMutation(...args);
    },
  };
});

vi.mock("../../chat/composer/composer-document-store.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../chat/composer/composer-document-store.ts")>();
  return {
    ...actual,
    replaceComposerDocumentDraft: async (
      ...args: Parameters<typeof actual.replaceComposerDocumentDraft>
    ) => {
      if (docHooks.onReplaceDraftStart) {
        const hook = docHooks.onReplaceDraftStart;
        docHooks.onReplaceDraftStart = null;
        await hook();
      }
      return actual.replaceComposerDocumentDraft(...args);
    },
    stageComposerMutation: async (
      ...args: Parameters<typeof actual.stageComposerMutation>
    ) => {
      if (docHooks.throwStageMutation) {
        throw new Error("unexpected stage throw");
      }
      return actual.stageComposerMutation(...args);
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
      `SYNTHETIC_CONTENT\n\`\`\``,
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

function seedCapabilities() {
  setPreflightReport({
    overall: "ok",
    probes: [],
    attachment_capabilities: {
      auto_attach_paste_bytes: 16 * 1024,
      max_inline_text_bytes: 64 * 1024,
      max_attachments: 8,
      max_references: 64,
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

describe("createChatViewRecovery ownership, concurrency, and rollback safety", () => {
  beforeEach(() => {
    docHooks.failSharedMutation = false;
    docHooks.throwStageMutation = false;
    docHooks.onReplaceDraftStart = null;
    resetComposerDocumentStoreForTests();
    resetSharedComposerDocumentsForTests();
    resetComposerAttachmentsForTests();
    resetComposerDraftsForTests();
    resetAppStateSnapshotForTests();
    seedCapabilities();
  });

  afterEach(() => {
    setLycaonClientForTest(null);
    resetUnfinishedRewindsForTests();
    docHooks.failSharedMutation = false;
    docHooks.throwStageMutation = false;
    docHooks.onReplaceDraftStart = null;
  });

  it("protects newer text and attachments added during listSessionMessages await", async () => {
    const sessionId = "sess-list-edit";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-le", "Old ask")], 0);
    flush();

    let releaseList!: () => void;
    let markListStarted!: () => void;
    const listStarted = new Promise<void>((resolve) => { markListStarted = resolve; });
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-le", issues: [] } as never)),
        rewindSession: vi.fn(async () => rewindResponse([], "Old ask")),
        listSessionMessages: vi.fn(async () => {
          markListStarted();
          await new Promise<void>((resolve) => { releaseList = resolve; });
          return [];
        }),
      }),
    );
    const sendWithStreamFollow = vi.fn(async () => true);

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
      await listStarted;

      updateComposerDocumentDraft({ projectId: PROJECT.id, sessionId }, "Typed during list await");
      await stageComposerMutation(
        { projectId: PROJECT.id, sessionId },
        [{ id: "user-new-1", kind: "path-file", name: "new.ts", projectId: PROJECT.id, rootId: "root-1", path: "src/new.ts" }],
      );

      releaseList();
      await retryPromise;

      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(composerDraftForSession(sessionId)).toBe("Typed during list await");
      expect(pendingAttachmentsForSession(sessionId).map((a) => a.id)).toEqual(["user-new-1"]);
    } finally {
      dispose();
    }
  });

  it("preserves a new attachment added during replaceComposerDocumentDraft await", async () => {
    const sessionId = "sess-draft-write-attach";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-dw", "Old ask")], 0);
    flush();

    docHooks.onReplaceDraftStart = async () => {
      await stageComposerMutation(
        { projectId: PROJECT.id, sessionId },
        [{ id: "added-during-draft", kind: "path-file", name: "added.ts", projectId: PROJECT.id, rootId: "root-1", path: "src/added.ts" }],
      );
    };
    const sendWithStreamFollow = vi.fn(async () => true);
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-dw", issues: [] } as never)),
        rewindSession: vi.fn(async () => rewindResponse([], "Old ask")),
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

      // Attachment added during replaceComposerDocumentDraft was NOT wiped by clear-all and blocked auto-send.
      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(pendingAttachmentsForSession(sessionId).map((a) => a.id)).toEqual(["added-during-draft"]);
    } finally {
      dispose();
    }
  });

  it("preserves newer overlapping edits during in-flight send", async () => {
    const sessionId = "sess-overlap";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-ov", "Old ask")], 0);
    flush();

    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-ov", issues: [] } as never)),
        rewindSession: vi.fn(async () => rewindResponse([pathPart("src/a.ts")], "Old ask")),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    let markSendStarted!: () => void;
    const sendStarted = new Promise<void>((resolve) => { markSendStarted = resolve; });
    let releaseSend!: (result: boolean) => void;
    const sendWithStreamFollow = vi.fn(() => {
      markSendStarted();
      return new Promise<boolean>((resolve) => { releaseSend = resolve; });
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
          sendWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      const retryPromise = recoveryApi.rewindAndRetryLastAsk()!();
      await sendStarted;

      updateComposerDocumentDraft({ projectId: PROJECT.id, sessionId }, "User newer edit");
      releaseSend(true);
      await retryPromise;

      expect(composerDraftForSession(sessionId)).toBe("User newer edit");
    } finally {
      dispose();
    }
  });

  it("fails safely on deferred session switch or reactive disposal without wrong-session send", async () => {
    const sessionA = "sess-route-a";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionA, [userMsg("m-ask-rt", "Restore me")], 0);
    flush();

    let releaseRewind!: () => void;
    let markRewindStarted!: () => void;
    const rewindStarted = new Promise<void>((resolve) => { markRewindStarted = resolve; });
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-rt", issues: [] } as never)),
        rewindSession: vi.fn(async () => {
          markRewindStarted();
          await new Promise<void>((resolve) => { releaseRewind = resolve; });
          return rewindResponse([pathPart("src/a.ts")], "Restore me");
        }),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    const liveProps = {
      appStore,
      projectId: PROJECT.id,
      sessionId: sessionA,
      projectDir: PROJECT_DIR,
      projects: { state: { projects: [PROJECT] } },
    };
    const sendWithStreamFollow = vi.fn(async () => true);
    const sendPromptWithStreamFollow = vi.fn(async () => true);

    let dispose!: () => void;
    let recoveryApi!: ReturnType<typeof createChatViewRecovery>;
    createRoot((d) => {
      dispose = d;
      recoveryApi = createChatViewRecovery(liveProps as never, {
        chatLive: () => false,
        sendWithStreamFollow,
        sendPromptWithStreamFollow,
        setComposerRehydrate: () => 0,
        setComposerRefocus: () => 0,
      });
    });

    const retryPromise = recoveryApi.rewindAndRetryLastAsk()!();
    await rewindStarted;

    // Dispose the chat view while rewind is in flight (route unmount).
    dispose();
    releaseRewind();
    await retryPromise;

    expect(sendWithStreamFollow).not.toHaveBeenCalled();
    expect(sendPromptWithStreamFollow).not.toHaveBeenCalled();
    expect(composerDraftForSession(sessionA)).toBe("Restore me");
    expect(pendingAttachmentsForSession(sessionA)).toHaveLength(1);
  });

  it("blocks auto-send when a pending ask or approval owns the composer and never re-previews on post-commit throw", async () => {
    const sessionId = "sess-owner-guard";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-og", "Restore safely")], 0);
    appStore.actions.removePendingSends = vi.fn(() => {
      throw new Error("unexpected post-commit store failure");
    });
    flush();

    const previewSessionRewind = vi.fn(async () => ({ plan_digest: "digest-og", issues: [] } as never));
    setLycaonClientForTest(
      stubClient({
        previewSessionRewind,
        rewindSession: vi.fn(async () => rewindResponse([pathPart("src/a.ts")], "Restore safely")),
        listSessionMessages: vi.fn(async () => []),
      }),
    );
    const sendWithStreamFollow = vi.fn(async () => true);
    const sendPromptWithStreamFollow = vi.fn(async () => true);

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
          sendPromptWithStreamFollow,
          hasPromptOwner: () => true,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();
      flush();

      expect(previewSessionRewind).toHaveBeenCalledTimes(1);
      expect(sendWithStreamFollow).not.toHaveBeenCalled();
      expect(sendPromptWithStreamFollow).not.toHaveBeenCalled();
      expect(composerDraftForSession(sessionId)).toBe("Restore safely");
      expect(pendingAttachmentsForSession(sessionId)).toHaveLength(1);
    } finally {
      dispose();
    }
  });

  it("settles rollback restaging failure observably for both refused and thrown restage", async () => {
    const sessionId = "sess-rollback-throw";
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(sessionId, [userMsg("m-ask-rbt", "Retry me")], 0);
    flush();

    setLycaonClientForTest(
      stubClient({
        previewSessionRewind: vi.fn(async () => ({ plan_digest: "digest-rbt", issues: [] } as never)),
        rewindSession: vi.fn(async () => rewindResponse([pathPart("src/a.ts")], "Retry me")),
        listSessionMessages: vi.fn(async () => []),
      }),
    );

    const sendPromptWithStreamFollow = vi.fn(async (payload) => {
      payload.onPendingSend?.("transcript");
      docHooks.throwStageMutation = true;
      return false;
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
          sendWithStreamFollow: vi.fn(async () => true),
          sendPromptWithStreamFollow,
          setComposerRehydrate: () => 0,
          setComposerRefocus: () => 0,
        },
      );
    });

    try {
      await recoveryApi.rewindAndRetryLastAsk()!();

      expect(composerDraftForSession(sessionId)).toBe("Retry me");
      expect(recoveryApi.committedRecovery()?.staging.ok).toBe(false);
      expect(recoveryApi.recoverError()).toContain("attachments could not be restored");
    } finally {
      dispose();
    }
  });
});
