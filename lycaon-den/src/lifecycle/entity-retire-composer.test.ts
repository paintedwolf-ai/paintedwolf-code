// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EMPTY_APP_STATE_V1 } from "../../shared/app-state-types.ts";
import { createNoticeStore } from "../notices/notice-store.ts";
import { createAttentionStore } from "../store/attention-store.ts";
import { createRecentsStore } from "../store/recents-store.ts";
import { getAppStateSnapshot, resetAppStateSnapshotForTests } from "../store/app-state-snapshot.ts";
import {
  composerDraftForSession,
  resetComposerDraftsForTests,
  setComposerDraft,
} from "../chat/composer/composer-drafts.ts";
import {
  pendingAttachmentsForSession,
  resetComposerAttachmentsForTests,
} from "../chat/composer/composer-attachment-store.ts";
import {
  acquireComposerDocumentLease,
  ensureComposerDocument,
  resetComposerDocumentStoreForTests,
  stageComposerMutation,
  updateComposerDocumentDraft,
} from "../chat/composer/composer-document-store.ts";
import {
  retireSharedComposerDocument,
  sharedComposerDocument,
  subscribeSharedComposerDocuments,
  type SharedComposerDocument,
} from "../chat/composer/shared-composer-document.ts";
import { deleteSession, retireSessionLocally, setSessionArchived } from "../chat/session/session-retirement.ts";
import { persistTranscriptViewportSnapshot } from "../chat/stream/transcript-viewport-state.ts";
import { stubClient } from "../test/client-fixture.ts";
import { createEntityRetire } from "./entity-retire.ts";

const hostBridge = vi.hoisted(() => ({
  isTauri: false,
  listener: undefined as ((event: { payload: SharedComposerDocument }) => void) | undefined,
}));

vi.mock("@tauri-apps/api/core", () => ({
  invoke: vi.fn(async () => undefined),
}));
vi.mock("../platform/windows/window-channel.ts", () => ({
  listenHostEvent: vi.fn(async (_event: string, cb: (event: { payload: SharedComposerDocument }) => void) => {
    hostBridge.listener = cb;
    return () => {
      if (hostBridge.listener === cb) hostBridge.listener = undefined;
    };
  }),
}));
vi.mock("../platform/desktop/notifications.ts", () => ({
  cancelNotificationsForSessions: vi.fn(async () => undefined),
}));
vi.mock("../ui/paged-view/source-view-session.ts", () => ({
  endSourceViewsForChat: vi.fn(),
}));
vi.mock("../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../platform/runtime.ts")>()),
  isTauriRuntime: () => hostBridge.isTauri,
}));

const sharedBehavior = vi.hoisted(() => ({
  mutationGate: undefined as Promise<void> | undefined,
}));

vi.mock("../chat/composer/shared-composer-document.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../chat/composer/shared-composer-document.ts")>();
  return {
    ...actual,
    applySharedComposerMutation: async (
      ...args: Parameters<typeof actual.applySharedComposerMutation>
    ) => {
      if (sharedBehavior.mutationGate) {
        const wait = sharedBehavior.mutationGate;
        sharedBehavior.mutationGate = undefined;
        await wait;
      }
      return actual.applySharedComposerMutation(...args);
    },
  };
});

function makeAttentionBus() {
  return {
    onAttentionEvent: () => () => undefined,
  };
}

function makePathAttachment(id: string, projectId: string, path: string) {
  return {
    id,
    kind: "path-file" as const,
    projectId,
    rootId: "root-1",
    path,
    name: path.split("/").pop() ?? path,
  };
}

describe("confirmed deletion composer retirement", () => {
  beforeEach(() => {
    localStorage.clear();
    hostBridge.isTauri = false;
    hostBridge.listener = undefined;
    sharedBehavior.mutationGate = undefined;
    resetAppStateSnapshotForTests({ ...EMPTY_APP_STATE_V1 });
    resetComposerAttachmentsForTests();
    resetComposerDraftsForTests();
    resetComposerDocumentStoreForTests();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("retires pending attachments, shared document, and persisted metadata on confirmed deletion without affecting neighbors", async () => {
    vi.useFakeTimers();
    const notices = createNoticeStore();
    const attention = createAttentionStore(() => null, makeAttentionBus());
    const recents = createRecentsStore();
    const retire = createEntityRetire({ notices, attention, recents });

    const gone = { projectId: "p1", sessionId: "gone" };
    const kept = { projectId: "p1", sessionId: "kept" };
    const goneAtt = makePathAttachment("att-gone", "p1", "src/gone.ts");
    const keptAtt = makePathAttachment("att-kept", "p1", "src/kept.ts");

    await ensureComposerDocument(gone);
    await acquireComposerDocumentLease(gone);
    await stageComposerMutation(gone, [goneAtt]);
    updateComposerDocumentDraft(gone, "draft in gone");

    await ensureComposerDocument(kept);
    await acquireComposerDocumentLease(kept);
    await stageComposerMutation(kept, [keptAtt]);
    updateComposerDocumentDraft(kept, "draft in kept");

    await vi.advanceTimersByTimeAsync(200);

    const client = stubClient({ deleteSession: vi.fn(async () => undefined) });
    const deleted = await deleteSession(
      {
        client: () => client,
        reportError: vi.fn(),
        removeProjectRow: vi.fn(),
        applyProjectRowPatches: vi.fn(async () => undefined),
        nextPinRank: () => 1,
        pinnedIds: () => [],
        refreshProjectRows: vi.fn(),
        retireLocally: (target, opts) =>
          retireSessionLocally(
            {
              activeChat: () => gone,
              recents,
              retireEntity: (scope, retireOpts) => retire.session(scope, retireOpts),
              resumeSession: vi.fn(async () => undefined),
              evictConversation: vi.fn(),
            },
            target,
            opts,
          ),
      },
      gone,
    );

    expect(deleted).toBe(true);
    expect(composerDraftForSession("gone")).toBe("");
    expect(pendingAttachmentsForSession("gone")).toEqual([]);
    expect(sharedComposerDocument(gone)).toBeUndefined();
    const persisted = getAppStateSnapshot().composerAttachments as Record<string, unknown> | undefined;
    expect(persisted?.["gone"]).toBeUndefined();

    // Neighbor session in the same project is untouched.
    expect(composerDraftForSession("kept")).toBe("draft in kept");
    expect(pendingAttachmentsForSession("kept")).toEqual([keptAtt]);
    expect(sharedComposerDocument(kept)?.draft).toBe("draft in kept");
  });

  it("prevents delayed publish, late completion, and rollback from resurrecting retired state while allowing new valid activity", async () => {
    vi.useFakeTimers();
    const notices = createNoticeStore();
    const attention = createAttentionStore(() => null, makeAttentionBus());
    const recents = createRecentsStore();
    const retire = createEntityRetire({ notices, attention, recents });

    // Case A: delayed debounced publish is cancelled and cannot resurrect draft.
    const delayed = { projectId: "p1", sessionId: "s-delayed" };
    await ensureComposerDocument(delayed);
    await acquireComposerDocumentLease(delayed);
    updateComposerDocumentDraft(delayed, "should not resurrect");
    retire.session(delayed, { confirmedDeletion: true });
    await vi.advanceTimersByTimeAsync(200);
    expect(composerDraftForSession("s-delayed")).toBe("");
    expect(sharedComposerDocument(delayed)).toBeUndefined();

    // Case B: late in-flight stage completion cannot resurrect draft, attachments, or shared document,
    // AND cannot wipe out fresh valid activity started BEFORE the old completion settles!
    const late = { projectId: "p1", sessionId: "s-late" };
    let resolveLate!: () => void;
    sharedBehavior.mutationGate = new Promise<void>((r) => { resolveLate = r; });
    const lateAtt = makePathAttachment("att-late", "p1", "src/late.ts");
    const lateStage = stageComposerMutation(late, [lateAtt], "late draft");
    await Promise.resolve();
    retire.session(late, { confirmedDeletion: true });

    // Start fresh valid activity BEFORE the old pre-retirement stage settles.
    updateComposerDocumentDraft(late, "fresh draft");
    const freshAtt = makePathAttachment("att-fresh", "p1", "src/fresh.ts");
    const freshStage = stageComposerMutation(late, [freshAtt]);

    // Now the older pre-retirement stage finally resolves: must NOT clobber fresh valid state!
    resolveLate();
    expect((await lateStage).ok).toBe(false);
    expect(await freshStage).toEqual({ ok: true });
    expect(composerDraftForSession("s-late")).toBe("fresh draft");
    expect(pendingAttachmentsForSession("s-late")).toEqual([freshAtt]);
    expect(sharedComposerDocument(late)?.attachments).toEqual([freshAtt]);

    // Case C: in-flight stage rejection rollback cannot resurrect prior state or clobber newer valid state.
    const rollback = { projectId: "p1", sessionId: "s-rollback" };
    const priorAtt = makePathAttachment("att-prior", "p1", "src/prior.ts");
    await stageComposerMutation(rollback, [priorAtt], "prior draft");
    let rejectStage!: (err: Error) => void;
    sharedBehavior.mutationGate = new Promise<void>((_, rej) => { rejectStage = rej; });
    const failingStage = stageComposerMutation(rollback, [makePathAttachment("att-new", "p1", "src/new.ts")]);
    await Promise.resolve();
    retire.session(rollback, { confirmedDeletion: true });
    rejectStage(new Error("stage failed"));
    expect((await failingStage).ok).toBe(false);
    expect(composerDraftForSession("s-rollback")).toBe("");
    expect(pendingAttachmentsForSession("s-rollback")).toEqual([]);
    expect(sharedComposerDocument(rollback)).toBeUndefined();
  });

  it("preserves composer state on unconfirmed missing-session retirement, absent project scope, failed deletion, and reversible archive", async () => {
    const notices = createNoticeStore();
    const attention = createAttentionStore(() => null, makeAttentionBus());
    const recents = createRecentsStore();
    const retire = createEntityRetire({ notices, attention, recents });
    const target = { projectId: "p1", sessionId: "s-preserve" };
    const att = makePathAttachment("att-preserve", "p1", "src/preserve.ts");
    await recents.replaceRecents([{ projectId: "p1", sessionId: "s-preserve", title: "active" }]);
    await stageComposerMutation(target, [att], "keep draft");

    // Default / unconfirmed retirement (e.g. hydration not_found) must NOT destroy composer state.
    retire.session(target);
    expect(composerDraftForSession("s-preserve")).toBe("keep draft");
    expect(pendingAttachmentsForSession("s-preserve")).toEqual([att]);
    expect(sharedComposerDocument(target)?.draft).toBe("keep draft");

    // Absent project scope even with confirmedDeletion: true must NOT destroy composer state.
    retire.session({ projectId: "", sessionId: "s-preserve" }, { confirmedDeletion: true });
    expect(composerDraftForSession("s-preserve")).toBe("keep draft");
    expect(pendingAttachmentsForSession("s-preserve")).toEqual([att]);

    // Re-seed recents before testing failed delete and reversible archive.
    await recents.replaceRecents([{ projectId: "p1", sessionId: "s-preserve", title: "active" }]);

    // Failed delete must not retire composer state.
    const failingClient = stubClient({
      deleteSession: vi.fn(async () => { throw new Error("network error"); }),
    });
    const failed = await deleteSession(
      {
        client: () => failingClient,
        reportError: vi.fn(),
        removeProjectRow: vi.fn(),
        applyProjectRowPatches: vi.fn(async () => undefined),
        nextPinRank: () => 1,
        pinnedIds: () => [],
        refreshProjectRows: vi.fn(),
        retireLocally: (t, opts) =>
          retireSessionLocally(
            {
              activeChat: () => null,
              recents,
              retireEntity: (scope, retireOpts) => retire.session(scope, retireOpts),
              resumeSession: vi.fn(async () => undefined),
              evictConversation: vi.fn(),
            },
            t,
            opts,
          ),
      },
      target,
    );
    expect(failed).toBe(false);
    expect(composerDraftForSession("s-preserve")).toBe("keep draft");
    expect(pendingAttachmentsForSession("s-preserve")).toEqual([att]);

    // Reversible archive hides from recents/notices without destroying composer draft or attachments.
    const archiveClient = stubClient({ updateSession: vi.fn(async () => ({}) as never) });
    const archived = await setSessionArchived(
      {
        client: () => archiveClient,
        reportError: vi.fn(),
        removeProjectRow: vi.fn(),
        applyProjectRowPatches: vi.fn(async () => undefined),
        nextPinRank: () => 1,
        pinnedIds: () => [],
        refreshProjectRows: vi.fn(),
        retireLocally: (t, opts) =>
          retireSessionLocally(
            {
              activeChat: () => null,
              recents,
              retireEntity: (scope, retireOpts) => retire.session(scope, retireOpts),
              resumeSession: vi.fn(async () => undefined),
              evictConversation: vi.fn(),
            },
            t,
            opts,
          ),
      },
      target,
      true,
    );
    expect(archived).toBe(true);
    await Promise.resolve();
    expect(recents.state.recents).toEqual([]);
    expect(composerDraftForSession("s-preserve")).toBe("keep draft");
    expect(pendingAttachmentsForSession("s-preserve")).toEqual([att]);
    expect(sharedComposerDocument(target)?.draft).toBe("keep draft");
  });

  it("sweeps provably project-owned orphaned sessions on confirmed project deletion while protecting unrelated projects", async () => {
    const notices = createNoticeStore();
    const attention = createAttentionStore(() => null, makeAttentionBus());
    const recents = createRecentsStore();
    const retire = createEntityRetire({ notices, attention, recents });

    await recents.replaceRecents([
      { projectId: "p1", sessionId: "s-recents", title: "in recents" },
      { projectId: "p2", sessionId: "s-keep", title: "neighbor" },
    ]);
    attention.apply({
      rows: [
        {
          session_id: "s-attn",
          project_id: "p1",
          class: "needs_you",
          reason: "checkpoint",
          since_at: "2026-12-28T00:00:00Z",
        },
      ],
    });

    for (const [projectId, sessionId, draft] of [
      ["p1", "s-recents", "recents draft"],
      ["p1", "s-attn", "attn draft"],
      ["p1", "s-orphan", "orphan draft"],
      ["p2", "s-keep", "neighbor draft"],
    ] as const) {
      setComposerDraft(sessionId, draft);
      await stageComposerMutation({ projectId, sessionId }, [makePathAttachment(`att-${sessionId}`, projectId, "a.ts")]);
      persistTranscriptViewportSnapshot(sessionId, { openKeys: [] });
    }

    // Project-only confirmed deletion (e.g. after missed per-session events on reconnect) + idempotent repeat.
    retire.project("p1");
    retire.project("p1");

    for (const sid of ["s-recents", "s-attn", "s-orphan"] as const) {
      expect(composerDraftForSession(sid)).toBe("");
      expect(pendingAttachmentsForSession(sid)).toEqual([]);
      expect(sharedComposerDocument({ projectId: "p1", sessionId: sid })).toBeUndefined();
      expect(getAppStateSnapshot().transcriptViewport?.byWindow.main?.bySession[sid]).toBeUndefined();
    }

    // Unrelated project p2 is completely preserved.
    expect(composerDraftForSession("s-keep")).toBe("neighbor draft");
    expect(pendingAttachmentsForSession("s-keep")).toHaveLength(1);
    expect(sharedComposerDocument({ projectId: "p2", sessionId: "s-keep" })).toBeDefined();
    expect(getAppStateSnapshot().transcriptViewport?.byWindow.main?.bySession["s-keep"]).toBeDefined();
  });

  it("ignores stale non-empty bridge events and clear echoes after retirement while accepting adjacent valid scopes", async () => {
    const gone = { projectId: "p1", sessionId: "s-bridge-gone" };
    const adjacent = { projectId: "p1", sessionId: "s-bridge-keep" };
    const goneAtt = makePathAttachment("att-bg", "p1", "src/bg.ts");
    const adjAtt = makePathAttachment("att-adj", "p1", "src/adj.ts");

    await stageComposerMutation(gone, [goneAtt], "before retire");
    const revAtRetire = sharedComposerDocument(gone)!.revision;

    hostBridge.isTauri = true;
    const stop = subscribeSharedComposerDocuments(() => undefined);
    await Promise.resolve();
    expect(hostBridge.listener).toBeDefined();

    retireSharedComposerDocument(gone);
    expect(sharedComposerDocument(gone)).toBeUndefined();

    // 1. Stale non-empty bridge event (revision <= retired floor) must NOT recreate retired document.
    hostBridge.listener!({
      payload: {
        ...gone,
        draft: "stale resurrected",
        attachments: [goneAtt],
        revision: revAtRetire,
      },
    });
    expect(sharedComposerDocument(gone)).toBeUndefined();

    // 2. Empty clear_shared_composer_document echo (revision = floor + 1) must NOT recreate retired document.
    hostBridge.listener!({
      payload: {
        ...gone,
        draft: "",
        attachments: [],
        revision: revAtRetire + 1,
      },
    });
    expect(sharedComposerDocument(gone)).toBeUndefined();

    // 3. Adjacent valid scope event is accepted normally.
    hostBridge.listener!({
      payload: {
        ...adjacent,
        draft: "adjacent live draft",
        attachments: [adjAtt],
        revision: 1,
      },
    });
    expect(sharedComposerDocument(adjacent)?.draft).toBe("adjacent live draft");
    expect(sharedComposerDocument(adjacent)?.attachments).toEqual([adjAtt]);

    stop();
  });
});
