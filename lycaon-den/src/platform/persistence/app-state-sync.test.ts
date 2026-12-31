// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const runtime = vi.hoisted(() => ({ tauri: false }));
const thisLabel = "main";
const listenMock = vi.hoisted(() =>
  vi.fn(
    async (
      _event: string,
      handler: (event: { payload: unknown }) => void,
    ) => {
      listenHandler = handler;
      return unlistenMock;
    },
  ),
);
const unlistenMock = vi.hoisted(() => vi.fn());
let listenHandler: ((event: { payload: unknown }) => void) | null = null;

const syncLayoutFromSnapshot = vi.hoisted(() => vi.fn());
const syncDebugPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncDisplayPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncNotificationPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncEditorPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncContextNavPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncOnboardingPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncWhatsNewFromSnapshot = vi.hoisted(() => vi.fn());
const syncShortcutPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncExternalOpenPrefsFromSnapshot = vi.hoisted(() => vi.fn());
const syncFirstTimeTipsFromSnapshot = vi.hoisted(() => vi.fn());
const syncHiddenProposalOverflowsFromSnapshot = vi.hoisted(() => vi.fn());
const loadTranscriptRowHeightsFromSnapshot = vi.hoisted(() => vi.fn());
const syncComposerDraftsFromSnapshot = vi.hoisted(() => vi.fn());
const syncUnfinishedRewindsFromSnapshot = vi.hoisted(() => vi.fn());
const reconcileUnfinishedRewindsFromSnapshot = vi.hoisted(() => vi.fn());
const syncFilesHotExitFromSnapshot = vi.hoisted(() => vi.fn());
const syncSessionFidelityFromSnapshot = vi.hoisted(() => vi.fn());
const syncFilesTreeViewFromSnapshot = vi.hoisted(() => vi.fn());
const syncReviewPaneFromSnapshot = vi.hoisted(() => vi.fn());
const setAppStateSnapshotSpy = vi.hoisted(() => vi.fn());
const patchAppStateMock = vi.hoisted(() => vi.fn(async (..._args: unknown[]): Promise<unknown> => _args[1]));
const loadAppStateMock = vi.hoisted(() => vi.fn(async () => ({ version: 1 as const })));
const parseAppState = vi.hoisted(() =>
  vi.fn((raw: unknown) => ({
    version: 1,
    ...(raw && typeof raw === "object" && !Array.isArray(raw) ? raw : {}),
  })),
);

vi.mock("../runtime.ts", () => ({
  isTauriRuntime: () => runtime.tauri,
}));

vi.mock("@tauri-apps/api/window", () => ({
  getCurrentWindow: () => ({ label: thisLabel }),
}));

vi.mock("@tauri-apps/api/event", () => ({
  listen: (...args: unknown[]) =>
    listenMock(...(args as [string, (event: { payload: unknown }) => void])),
}));

vi.mock("../../layout/layout-preferences.ts", () => ({
  syncLayoutFromSnapshot: (...args: unknown[]) =>
    syncLayoutFromSnapshot(...args),
}));
vi.mock("../../settings/system/debug-prefs.ts", () => ({
  syncDebugPrefsFromSnapshot: (...args: unknown[]) =>
    syncDebugPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/appearance/display-prefs.ts", () => ({
  syncDisplayPrefsFromSnapshot: (...args: unknown[]) =>
    syncDisplayPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/chat/notification-prefs.ts", () => ({
  syncNotificationPrefsFromSnapshot: (...args: unknown[]) =>
    syncNotificationPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/editor/editor-prefs.ts", () => ({
  syncEditorPrefsFromSnapshot: (...args: unknown[]) =>
    syncEditorPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/editor/context-nav-prefs.ts", () => ({
  syncContextNavPrefsFromSnapshot: (...args: unknown[]) =>
    syncContextNavPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/system/onboarding-prefs.ts", () => ({
  syncOnboardingPrefsFromSnapshot: (...args: unknown[]) =>
    syncOnboardingPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/system/whats-new-prefs.ts", () => ({
  syncWhatsNewFromSnapshot: (...args: unknown[]) =>
    syncWhatsNewFromSnapshot(...args),
}));
vi.mock("../../settings/system/shortcut-prefs.ts", () => ({
  syncShortcutPrefsFromSnapshot: (...args: unknown[]) =>
    syncShortcutPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/editor/external-open-prefs.ts", () => ({
  syncExternalOpenPrefsFromSnapshot: (...args: unknown[]) =>
    syncExternalOpenPrefsFromSnapshot(...args),
}));
vi.mock("../../settings/system/first-time-tips-prefs.ts", () => ({
  syncFirstTimeTipsFromSnapshot: (...args: unknown[]) =>
    syncFirstTimeTipsFromSnapshot(...args),
}));
vi.mock("../../watches/watches-store.ts", () => ({
  syncHiddenProposalOverflowsFromSnapshot: (...args: unknown[]) =>
    syncHiddenProposalOverflowsFromSnapshot(...args),
}));
vi.mock("../../chat/transcript/layout/transcript-row-heights-persist.ts", () => ({
  loadTranscriptRowHeightsFromSnapshot: (...args: unknown[]) =>
    loadTranscriptRowHeightsFromSnapshot(...args),
}));
vi.mock("../../chat/composer/composer-drafts.ts", () => ({
  syncComposerDraftsFromSnapshot: (...args: unknown[]) =>
    syncComposerDraftsFromSnapshot(...args),
}));
vi.mock("../../chat/recovery/session-recovery.ts", () => ({
  syncUnfinishedRewindsFromSnapshot: (...args: unknown[]) =>
    syncUnfinishedRewindsFromSnapshot(...args),
  reconcileUnfinishedRewindsFromSnapshot: (...args: unknown[]) =>
    reconcileUnfinishedRewindsFromSnapshot(...args),
}));
vi.mock("../../files/documents/files-hot-exit.ts", () => ({
  syncFilesHotExitFromSnapshot: (...args: unknown[]) =>
    syncFilesHotExitFromSnapshot(...args),
}));
vi.mock("../../files/editor/editor-session-fidelity.ts", () => ({
  syncSessionFidelityFromSnapshot: (...args: unknown[]) =>
    syncSessionFidelityFromSnapshot(...args),
}));
vi.mock("../../files/tree/files-tree-view-state.ts", () => ({
  syncFilesTreeViewFromSnapshot: (...args: unknown[]) =>
    syncFilesTreeViewFromSnapshot(...args),
}));
vi.mock("../../files/review/review-pane.ts", () => ({
  syncReviewPaneFromSnapshot: (...args: unknown[]) =>
    syncReviewPaneFromSnapshot(...args),
}));
vi.mock("./app-state.ts", () => ({
  loadAppState: () => loadAppStateMock(),
  patchAppState: (...args: unknown[]) => patchAppStateMock(...args),
}));

vi.mock("../../store/app-state-snapshot.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../store/app-state-snapshot.ts")>();
  return {
    ...actual,
    setAppStateSnapshot: (...args: Parameters<typeof actual.setAppStateSnapshot>) => {
      setAppStateSnapshotSpy(...args);
      return actual.setAppStateSnapshot(...args);
    },
  };
});

vi.mock("./app-state-parse.ts", () => ({
  parseAppState: (raw: unknown) => parseAppState(raw),
}));

import {
  getAppStateSnapshot,
  patchUnfinishedRewinds,
  persistAppState,
  resetAppStateSnapshotForTests,
} from "../../store/app-state-snapshot.ts";
import {
  applyBootAppStateSnapshot,
  applyDevicePrefsFromSnapshot,
  subscribeAppStateBroadcast,
} from "./app-state-sync.ts";

function clearSyncMocks(): void {
  syncLayoutFromSnapshot.mockClear();
  syncDebugPrefsFromSnapshot.mockClear();
  syncDisplayPrefsFromSnapshot.mockClear();
  syncNotificationPrefsFromSnapshot.mockClear();
  syncEditorPrefsFromSnapshot.mockClear();
  syncContextNavPrefsFromSnapshot.mockClear();
  syncOnboardingPrefsFromSnapshot.mockClear();
  syncWhatsNewFromSnapshot.mockClear();
  syncShortcutPrefsFromSnapshot.mockClear();
  syncExternalOpenPrefsFromSnapshot.mockClear();
  syncFirstTimeTipsFromSnapshot.mockClear();
  syncHiddenProposalOverflowsFromSnapshot.mockClear();
  loadTranscriptRowHeightsFromSnapshot.mockClear();
  syncComposerDraftsFromSnapshot.mockClear();
  syncUnfinishedRewindsFromSnapshot.mockClear();
  reconcileUnfinishedRewindsFromSnapshot.mockClear();
  syncFilesHotExitFromSnapshot.mockClear();
  syncSessionFidelityFromSnapshot.mockClear();
  syncFilesTreeViewFromSnapshot.mockClear();
  syncReviewPaneFromSnapshot.mockClear();
  setAppStateSnapshotSpy.mockClear();
  patchAppStateMock.mockClear();
  loadAppStateMock.mockClear();
  resetAppStateSnapshotForTests();
  parseAppState.mockClear();
  listenMock.mockClear();
  unlistenMock.mockClear();
  listenHandler = null;
}

describe("app-state-sync", () => {
  beforeEach(() => {
    runtime.tauri = false;
    clearSyncMocks();
  });

  afterEach(() => {
    resetAppStateSnapshotForTests();
    vi.useRealTimers();
  });

  it("boot applies all four groups", () => {
    applyBootAppStateSnapshot();
    expect(syncLayoutFromSnapshot).toHaveBeenCalledOnce();
    expect(syncExternalOpenPrefsFromSnapshot).toHaveBeenCalledOnce();
    expect(syncFirstTimeTipsFromSnapshot).toHaveBeenCalledOnce();
    expect(syncHiddenProposalOverflowsFromSnapshot).toHaveBeenCalledOnce();
    expect(loadTranscriptRowHeightsFromSnapshot).toHaveBeenCalledOnce();
    expect(syncComposerDraftsFromSnapshot).toHaveBeenCalledOnce();
    expect(syncFilesHotExitFromSnapshot).toHaveBeenCalledOnce();
    expect(syncSessionFidelityFromSnapshot).toHaveBeenCalledOnce();
    expect(syncFilesTreeViewFromSnapshot).toHaveBeenCalledOnce();
    expect(syncReviewPaneFromSnapshot).toHaveBeenCalledOnce();
  });

  it("device prefs omit the surface-specific destructive syncs", () => {
    applyDevicePrefsFromSnapshot();
    expect(syncLayoutFromSnapshot).toHaveBeenCalledOnce();
    expect(syncHiddenProposalOverflowsFromSnapshot).not.toHaveBeenCalled();
    expect(loadTranscriptRowHeightsFromSnapshot).not.toHaveBeenCalled();
    expect(syncComposerDraftsFromSnapshot).not.toHaveBeenCalled();
    expect(syncFilesHotExitFromSnapshot).not.toHaveBeenCalled();
    expect(syncSessionFidelityFromSnapshot).not.toHaveBeenCalled();
    expect(syncFilesTreeViewFromSnapshot).not.toHaveBeenCalled();
    expect(syncReviewPaneFromSnapshot).not.toHaveBeenCalled();
  });

  it("no-op outside Tauri", () => {
    runtime.tauri = false;
    const stop = subscribeAppStateBroadcast();
    expect(typeof stop).toBe("function");
    expect(listenMock).not.toHaveBeenCalled();
    stop();
  });

  it("ignores a broadcast this window originated", async () => {
    runtime.tauri = true;
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());
    expect(listenHandler).not.toBeNull();
    listenHandler!({
      payload: {
        originLabel: thisLabel,
        patch: { display: { diffWordWrap: true } },
      },
    });
    expect(setAppStateSnapshotSpy).not.toHaveBeenCalled();
    expect(syncLayoutFromSnapshot).not.toHaveBeenCalled();
    expect(loadTranscriptRowHeightsFromSnapshot).not.toHaveBeenCalled();
    stop();
  });

  it("applies a current host broadcast from another window", async () => {
    runtime.tauri = true;
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());
    listenHandler!({
      payload: {
        originLabel: "stage-files-1",
        // Peers receive only the changed slices.
        patch: { display: { diffWordWrap: true } },
      },
    });
    expect(setAppStateSnapshotSpy).toHaveBeenCalledOnce();
    expect(setAppStateSnapshotSpy.mock.calls[0]![0]).toMatchObject({
      display: { diffWordWrap: true },
    });
    // Unchanged slices remain in the local snapshot.
    expect(parseAppState).toHaveBeenCalledWith(
      expect.objectContaining({ display: { diffWordWrap: true } }),
    );
    expect(syncLayoutFromSnapshot).toHaveBeenCalledOnce();
    expect(syncDisplayPrefsFromSnapshot).toHaveBeenCalledOnce();
    stop();
  });

  it("preserves unwritten local display edits while adopting peer display fields through mergePeerDisplayPatch", async () => {
    runtime.tauri = true;
    resetAppStateSnapshotForTests({
      version: 1,
      recents: [],
      display: { diffWordWrap: true, diffCollapsed: true },
    });
    void persistAppState({ display: { diffWordWrap: false } });
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());

    listenHandler!({
      payload: {
        originLabel: "other-window",
        patch: {
          display: { diffWordWrap: true, diffCollapsed: false },
        },
      },
    });

    expect(setAppStateSnapshotSpy).toHaveBeenCalledOnce();
    expect(getAppStateSnapshot().display).toMatchObject({
      diffWordWrap: false,
      diffCollapsed: false,
    });
    stop();
  });

  it("a broadcast never runs the destructive syncs", async () => {
    runtime.tauri = true;
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());
    listenHandler!({
      payload: {
        originLabel: "other",
        patch: { display: { diffWordWrap: true } },
      },
    });
    expect(loadTranscriptRowHeightsFromSnapshot).not.toHaveBeenCalled();
    expect(syncComposerDraftsFromSnapshot).not.toHaveBeenCalled();
    expect(syncFilesHotExitFromSnapshot).not.toHaveBeenCalled();
    expect(syncSessionFidelityFromSnapshot).not.toHaveBeenCalled();
    expect(syncFilesTreeViewFromSnapshot).not.toHaveBeenCalled();
    expect(syncReviewPaneFromSnapshot).not.toHaveBeenCalled();
    expect(syncHiddenProposalOverflowsFromSnapshot).not.toHaveBeenCalled();
    stop();
  });

  it("unrelated peer broadcast preserves local hiddenProposalOverflows", async () => {
    runtime.tauri = true;
    resetAppStateSnapshotForTests({
      version: 1,
      recents: [],
      hiddenProposalOverflows: { "sess-local": "watch-3:watch-5" },
    });
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());
    listenHandler!({
      payload: {
        originLabel: "other",
        patch: { display: { diffWordWrap: true } },
      },
    });
    expect(setAppStateSnapshotSpy).toHaveBeenCalledOnce();
    expect(setAppStateSnapshotSpy.mock.calls[0]![0]).toMatchObject({
      display: { diffWordWrap: true },
      hiddenProposalOverflows: { "sess-local": "watch-3:watch-5" },
    });
    expect(syncHiddenProposalOverflowsFromSnapshot).not.toHaveBeenCalled();
    stop();
  });

  it("older peer hiddenProposalOverflows slice cannot roll back an unwritten local hide", async () => {
    runtime.tauri = true;
    void persistAppState({
      hiddenProposalOverflows: { "sess-local": "watch-3:watch-5" },
    });
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());

    listenHandler!({
      payload: {
        originLabel: "other",
        patch: { hiddenProposalOverflows: { "sess-peer": "watch-3:watch-4" } },
      },
    });
    expect(setAppStateSnapshotSpy).toHaveBeenCalledTimes(1);
    expect(setAppStateSnapshotSpy.mock.calls[0]![0]).toMatchObject({
      hiddenProposalOverflows: { "sess-local": "watch-3:watch-5" },
    });

    listenHandler!({
      payload: {
        originLabel: "other",
        patch: { hiddenProposalOverflows: null },
      },
    });
    expect(setAppStateSnapshotSpy).toHaveBeenCalledTimes(2);
    expect(setAppStateSnapshotSpy.mock.calls[1]![0]).toMatchObject({
      hiddenProposalOverflows: { "sess-local": "watch-3:watch-5" },
    });
    expect(syncHiddenProposalOverflowsFromSnapshot).not.toHaveBeenCalled();
    stop();
  });

  it("ignores a payload with no patch", async () => {
    runtime.tauri = true;
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());
    listenHandler!({
      payload: { originLabel: "other" },
    });
    expect(setAppStateSnapshotSpy).not.toHaveBeenCalled();
    expect(syncLayoutFromSnapshot).not.toHaveBeenCalled();
    stop();
  });

  it("reconciles unfinishedRewinds when a peer window updates or clears them", async () => {
    runtime.tauri = true;
    const localEntry = {
      projectId: "proj-1",
      sessionId: "sess-local",
      action: "rewind" as const,
      messageId: "m-local",
      operationId: "op-local",
      planDigest: "dg-local",
      savedAt: 1_800_000_000_100,
    };
    const peerEntry = {
      projectId: "proj-1",
      sessionId: "sess-peer",
      action: "rewind" as const,
      messageId: "m-1",
      operationId: "op-1",
      planDigest: "dg-1",
      savedAt: 1_800_000_000_000,
    };
    void patchUnfinishedRewinds({ "sess-local": localEntry });
    const stop = subscribeAppStateBroadcast();
    await vi.waitFor(() => expect(listenMock).toHaveBeenCalledOnce());

    listenHandler!({
      payload: {
        originLabel: "other-window",
        patch: { unfinishedRewinds: { "sess-peer": peerEntry } },
      },
    });
    expect(setAppStateSnapshotSpy).toHaveBeenCalledTimes(1);
    expect(setAppStateSnapshotSpy.mock.calls[0]![0]).toMatchObject({
      unfinishedRewinds: { "sess-local": localEntry, "sess-peer": peerEntry },
    });
    expect(reconcileUnfinishedRewindsFromSnapshot).toHaveBeenCalledTimes(1);

    // Clear the pending local patch before verifying a peer null clears unfinishedRewinds.
    resetAppStateSnapshotForTests({
      version: 1,
      recents: [],
      unfinishedRewinds: { "sess-peer": peerEntry },
    });
    listenHandler!({
      payload: {
        originLabel: "other-window",
        patch: { unfinishedRewinds: null },
      },
    });
    expect(setAppStateSnapshotSpy).toHaveBeenCalledTimes(2);
    expect(setAppStateSnapshotSpy.mock.calls[1]![0]).not.toHaveProperty("unfinishedRewinds");
    expect(reconcileUnfinishedRewindsFromSnapshot).toHaveBeenCalledTimes(2);
    stop();
  });
});
