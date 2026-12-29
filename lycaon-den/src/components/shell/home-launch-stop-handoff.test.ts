// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { HomeStart } from "../../api/types.ts";
import {
  composerDraftForSession,
  resetComposerDraftsForTests,
} from "../../chat/composer/composer-drafts.ts";
import { resetComposerAttachmentsForTests } from "../../chat/composer/composer-attachment-store.ts";
import {
  resetComposerDocumentStoreForTests,
  updateComposerDocumentDraft,
} from "../../chat/composer/composer-document-store.ts";
import { haltLaunch } from "../../home/launch/home-launch-driver.ts";
import { applyHostState, homeLaunches, updateLaunch, waitForHomeSubmission } from "../../home/launch/home-launches.ts";
import { memoryHomeOutbox } from "../../home/launch/home-outbox-memory.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { resetHomeLaunchesForTest } from "../../test/home-launch-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createHomeLaunchController } from "./home-launch-controller.ts";

const connection = vi.hoisted(() => ({
  client: null as LycaonClient | null,
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => connection.client,
}));

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  isTauriRuntime: () => false,
}));

const disposers: Array<() => void> = [];

function createRealControllerFixture() {
  const fixture = createRoot((end) => {
    disposers.push(end);
    const appStore = createAppStore();
    const shell = createShellStore("connected");
    const showProjects = vi.fn();
    const resumeSession = vi.fn(async () => {});
    const controller = createHomeLaunchController({
      shell,
      appStore,
      recents: createRecentsStore(),
      showProjects,
      resumeSession,
    });
    return { appStore, shell, controller, showProjects, resumeSession };
  });
  fixture.appStore.actions.setSidecarStatus("connected");
  return fixture;
}

function makeFakeClient(
  storeId: string,
  personId: string,
  opts?: {
    stopReturnsAdmitted?: boolean;
    onSendPrompt?: () => Promise<void>;
  },
) {
  const stoppedView = (launchId: string): HomeStart => ({
    launch_id: launchId,
    phase: "stopped",
    revision: 10,
    first_prompt: { operation_id: launchId, admitted: false },
  } as HomeStart);
  const boundView = (launchId: string, admitted: boolean, revision: number): HomeStart => ({
    launch_id: launchId,
    phase: "session_bound",
    revision,
    project_id: "proj-stop",
    session_id: "sess-stop",
    session_status: "idle",
    first_prompt: { operation_id: launchId, admitted },
  } as HomeStart);

  const stopHomeStart = vi.fn(async (launchId: string): Promise<HomeStart> =>
    opts?.stopReturnsAdmitted ? boundView(launchId, true, 5) : stoppedView(launchId));
  const getHomeStartCapabilities = vi.fn(async () => ({
    protocol_version: 1,
    store_id: storeId,
    person_id: personId,
  }));
  const reserveHomeStart = vi.fn(async (launchId: string): Promise<HomeStart> =>
    opts?.stopReturnsAdmitted ? boundView(launchId, false, 2) : stoppedView(launchId));
  const getHomeStart = vi.fn(async (launchId: string): Promise<HomeStart> =>
    opts?.stopReturnsAdmitted ? boundView(launchId, false, 2) : stoppedView(launchId));
  const sendPrompt = vi.fn(async () => {
    if (opts?.onSendPrompt) await opts.onSendPrompt();
    return { status: "queued" as const };
  });

  const client = stubClient({
    getHomeStartCapabilities,
    stopHomeStart,
    reserveHomeStart,
    getHomeStart,
    sendPrompt,
    reissueHomeStartFirstPrompt: vi.fn(),
  });
  return { client, getHomeStartCapabilities, stopHomeStart, sendPrompt };
}

describe("home launch controller + driver stop handoff and host-checked stop", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    connection.client = null;
    resetAppStateSnapshotForTests();
    resetComposerDraftsForTests();
    resetComposerAttachmentsForTests();
    resetComposerDocumentStoreForTests();
  });

  afterEach(() => {
    for (const record of homeLaunches.pending()) haltLaunch(record.launchId);
    while (disposers.length > 0) disposers.pop()?.();
  });

  it("preserves edited follow-up text when Stop lands after first-message admission and recovers across reload", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);

    let sendStarted!: () => void;
    const sendStartedPromise = new Promise<void>((resolve) => { sendStarted = resolve; });
    const neverFinishSend = new Promise<void>(() => undefined);

    const { client, stopHomeStart } = makeFakeClient("store-1", "person-1", {
      stopReturnsAdmitted: true,
      onSendPrompt: () => {
        sendStarted();
        return neverFinishSend;
      },
    });
    connection.client = client;

    // Block immediate follow-up staging with an existing draft so reload recovery is also exercised.
    const chat = { projectId: "proj-stop", sessionId: "sess-stop" };
    updateComposerDocumentDraft(chat, "Existing draft");

    const first = createRealControllerFixture();
    const id = first.controller.submit({
      compositionId: "idea-stop-handoff",
      compositionRevision: 1,
      text: "Original prompt",
      mode: "agent",
      attachments: [],
    });
    await waitForHomeSubmission(id);
    await sendStartedPromise;

    // Edit while send is in flight, then press Stop; the engine reports the first prompt was already admitted.
    first.controller.edit(id, "Edited before stop");
    first.controller.stop(id);

    await vi.waitFor(() => expect(stopHomeStart).toHaveBeenCalledWith(id));
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("send_refused"));
    expect(homeLaunches.record(id)?.proposedText).toBe("Edited before stop");

    // Clear the conflicting composer draft and reload: the edited follow-up is staged, not lost.
    updateComposerDocumentDraft(chat, "");
    resetHomeLaunchesForTest(outbox);
    const reloaded = createRealControllerFixture();
    await reloaded.controller.load();

    await vi.waitFor(() => expect(composerDraftForSession(chat.sessionId)).toBe("Edited before stop"));
    await vi.waitFor(() => expect(homeLaunches.record(id)).toBeUndefined());
  });

  it.each(["discard", "editOnHome", "startAgain"] as const)(
    "%s sends stopHomeStart only when connected to the launch's bound host",
    async (action) => {
      const outbox = memoryHomeOutbox();
      resetHomeLaunchesForTest(outbox);

      const other = makeFakeClient("store-other", "person-other");
      connection.client = other.client;

      const { controller } = createRealControllerFixture();
      const id = controller.submit({
        compositionId: `idea-${action}-other`,
        compositionRevision: 1,
        text: "Bound launch",
        mode: "agent",
        attachments: [],
      });
      await waitForHomeSubmission(id);
      haltLaunch(id);
      updateLaunch(id, (r) => ({ ...r, host: { storeId: "store-1", personId: "person-1" } }));
      applyHostState(id, {
        launch_id: id,
        phase: "session_bound",
        revision: 2,
        project_id: "proj-1",
        session_id: "sess-1",
        first_prompt: { operation_id: id, admitted: false },
      } as HomeStart);

      controller[action](id);
      await vi.waitFor(() => expect(other.getHomeStartCapabilities).toHaveBeenCalled());
      await Promise.resolve();
      expect(other.stopHomeStart).not.toHaveBeenCalled();

      // Same host: stopHomeStart IS called.
      const same = makeFakeClient("store-1", "person-1");
      connection.client = same.client;
      const idSame = controller.submit({
        compositionId: `idea-${action}-same`,
        compositionRevision: 1,
        text: "Bound launch same host",
        mode: "agent",
        attachments: [],
      });
      await waitForHomeSubmission(idSame);
      haltLaunch(idSame);
      updateLaunch(idSame, (r) => ({ ...r, host: { storeId: "store-1", personId: "person-1" } }));
      applyHostState(idSame, {
        launch_id: idSame,
        phase: "session_bound",
        revision: 2,
        project_id: "proj-1",
        session_id: "sess-1",
        first_prompt: { operation_id: idSame, admitted: false },
      } as HomeStart);

      controller[action](idSame);
      await vi.waitFor(() => expect(same.stopHomeStart).toHaveBeenCalledWith(idSame));
    },
  );
});
