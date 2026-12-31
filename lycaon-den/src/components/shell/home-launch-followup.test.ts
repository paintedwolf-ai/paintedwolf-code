// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { HomeStart } from "../../api/types.ts";
import { resetAppStateSnapshotForTests } from "../../store/app-state-snapshot.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import {
  composerDraftForSession,
  resetComposerDraftsForTests,
} from "../../chat/composer/composer-drafts.ts";
import { resetComposerAttachmentsForTests } from "../../chat/composer/composer-attachment-store.ts";
import {
  acquireComposerDocumentLease,
  ensureComposerDocument,
  resetComposerDocumentStoreForTests,
  updateComposerDocumentDraft,
} from "../../chat/composer/composer-document-store.ts";
import { sharedComposerDocument } from "../../chat/composer/shared-composer-document.ts";
import { configureLaunchDriver, driveLaunch, wakeLaunch } from "../../home/launch/home-launch-driver.ts";
import {
  applyHostState,
  homeLaunches,
  updateLaunch,
  waitForHomeSubmission,
} from "../../home/launch/home-launches.ts";
import { memoryHomeOutbox } from "../../home/launch/home-outbox-memory.ts";
import { resetHomeLaunchesForTest } from "../../test/home-launch-fixture.ts";
import { createHomeLaunchController } from "./home-launch-controller.ts";

vi.mock("../../home/launch/home-launch-driver.ts", () => ({
  configureLaunchDriver: vi.fn(),
  driveLaunch: vi.fn(),
  haltLaunch: vi.fn(),
  wakeLaunch: vi.fn(),
}));

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => null,
}));

const sharedBehavior = vi.hoisted(() => ({
  failNextMutation: false,
  mutationGate: undefined as Promise<void> | undefined,
  onMutationEnter: undefined as (() => void) | undefined,
}));

vi.mock("../../chat/composer/shared-composer-document.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../chat/composer/shared-composer-document.ts")>();
  return {
    ...actual,
    applySharedComposerMutation: async (
      ...args: Parameters<typeof actual.applySharedComposerMutation>
    ) => {
      if (sharedBehavior.onMutationEnter) {
        const notify = sharedBehavior.onMutationEnter;
        sharedBehavior.onMutationEnter = undefined;
        notify();
      }
      if (sharedBehavior.mutationGate) {
        const wait = sharedBehavior.mutationGate;
        sharedBehavior.mutationGate = undefined;
        await wait;
      }
      if (sharedBehavior.failNextMutation) {
        sharedBehavior.failNextMutation = false;
        throw new Error("shared staging unavailable");
      }
      return actual.applySharedComposerMutation(...args);
    },
  };
});

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  isTauriRuntime: () => false,
}));

const baseDraft = {
  compositionId: "idea-1",
  compositionRevision: 1,
  text: "Initial prompt",
  mode: "agent" as const,
  attachments: [],
};

function admittedHostState(launchId: string, projectId: string, sessionId: string): HomeStart {
  return {
    launch_id: launchId,
    phase: "session_bound",
    revision: 3,
    project_id: projectId,
    session_id: sessionId,
    first_prompt: { operation_id: launchId, admitted: true },
  } as HomeStart;
}

const disposers: Array<() => void> = [];

/** A reload forgets this window's composer memory; only the outbox survives. */
function reloadWindow(outbox: ReturnType<typeof memoryHomeOutbox>): void {
  resetHomeLaunchesForTest(outbox);
  resetComposerDraftsForTests();
  resetComposerDocumentStoreForTests();
}

/** Ends the staging held by the window that was reloaded, as a refusal. */
async function endHeldStaging(release: () => void): Promise<void> {
  sharedBehavior.failNextMutation = true;
  release();
  await vi.waitFor(() => expect(sharedBehavior.failNextMutation).toBe(false));
}

function createControllerFixture() {
  return createRoot((end) => {
    disposers.push(end);
    const shell = createShellStore("connected");
    const showProjects = vi.fn();
    const resumeSession = vi.fn(async () => {});
    const controller = createHomeLaunchController({
      shell,
      appStore: createAppStore(),
      recents: createRecentsStore(),
      showProjects,
      resumeSession,
    });
    const handoff = vi.mocked(configureLaunchDriver).mock.calls.at(-1)![0].handoff;
    return { shell, controller, showProjects, resumeSession, handoff };
  });
}

describe("home launch durable follow-up handoff", () => {
  beforeEach(() => {
    localStorage.clear();
    vi.clearAllMocks();
    sharedBehavior.failNextMutation = false;
    sharedBehavior.mutationGate = undefined;
    sharedBehavior.onMutationEnter = undefined;
    resetAppStateSnapshotForTests();
    resetComposerAttachmentsForTests();
    resetComposerDraftsForTests();
    resetComposerDocumentStoreForTests();
  });

  afterEach(() => {
    while (disposers.length > 0) disposers.pop()!();
  });

  it("stages follow-up into an empty composer and forgets the launch once applied", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const { controller, shell, resumeSession, handoff } = createControllerFixture();
    const chat = { projectId: "proj-1", sessionId: "sess-1" };

    const id = controller.submit(baseDraft);
    await waitForHomeSubmission(id);
    applyHostState(id, admittedHostState(id, chat.projectId, chat.sessionId));
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Follow-up edit" }));

    handoff(id, chat, "Follow-up edit");

    await vi.waitFor(() => expect(homeLaunches.record(id)).toBeUndefined());
    expect(composerDraftForSession(chat.sessionId)).toBe("Follow-up edit");
    expect(sharedComposerDocument(chat)?.draft).toBe("Follow-up edit");
    expect(shell.state.launch).toEqual({ launchId: id, bound: chat });
    expect(resumeSession).toHaveBeenCalledWith(expect.objectContaining(chat));
  });

  it("retains follow-up durably through reload after failed staging without resending initial prompt", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const first = createControllerFixture();
    const chat = { projectId: "proj-1", sessionId: "sess-reload" };

    const id = first.controller.submit(baseDraft);
    await waitForHomeSubmission(id);
    applyHostState(id, admittedHostState(id, chat.projectId, chat.sessionId));
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Survive reload" }));
    // Allow outbox manifest write to settle before handoff failure.
    await vi.waitFor(async () => {
      const manifest = await outbox.read();
      expect(manifest.launches.find((l) => l.launchId === id)?.proposedText).toBe("Survive reload");
    });

    sharedBehavior.failNextMutation = true;
    first.handoff(id, chat, "Survive reload");

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toBeDefined());
    expect(homeLaunches.record(id)?.proposedText).toBe("Survive reload");
    expect(composerDraftForSession(chat.sessionId)).toBe("");

    // Simulate reload with the same durable outbox: must recover follow-up WITHOUT calling driveLaunch (no resend).
    vi.mocked(driveLaunch).mockClear();
    resetHomeLaunchesForTest(outbox);
    const reloaded = createControllerFixture();
    await reloaded.controller.load();

    await vi.waitFor(() => expect(composerDraftForSession(chat.sessionId)).toBe("Survive reload"));
    await vi.waitFor(() => expect(homeLaunches.record(id)).toBeUndefined());
    expect(driveLaunch).not.toHaveBeenCalledWith(id);

    // Retry after consumption is a no-op (consumes once).
    updateComposerDocumentDraft(chat, "");
    reloaded.controller.retry(id);
    await Promise.resolve();
    expect(composerDraftForSession(chat.sessionId)).toBe("");
  });

  it("leaves an occupied user draft intact across handoff and openChat, then consumes once on retry", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const { controller, resumeSession, handoff } = createControllerFixture();
    const chat = { projectId: "proj-1", sessionId: "sess-busy" };

    await ensureComposerDocument(chat);
    await acquireComposerDocumentLease(chat);
    updateComposerDocumentDraft(chat, "User existing draft");

    const id = controller.submit(baseDraft);
    await waitForHomeSubmission(id);
    applyHostState(id, admittedHostState(id, chat.projectId, chat.sessionId));
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Queued follow-up" }));

    handoff(id, chat, "Queued follow-up");
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toBeDefined());

    // Existing user draft stays intact and launch stays durable.
    expect(composerDraftForSession(chat.sessionId)).toBe("User existing draft");
    expect(homeLaunches.record(id)?.proposedText).toBe("Queued follow-up");

    // openChat opens the chat without discarding the unconsumed follow-up or overwriting the draft.
    controller.openChat(id);
    expect(resumeSession).toHaveBeenCalledWith(expect.objectContaining(chat));
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toBeDefined());
    expect(composerDraftForSession(chat.sessionId)).toBe("User existing draft");
    expect(homeLaunches.record(id)?.proposedText).toBe("Queued follow-up");

    // Once the user clears the draft and retries, follow-up stages and consumes exactly once.
    updateComposerDocumentDraft(chat, "");
    controller.retry(id);
    await vi.waitFor(() => expect(composerDraftForSession(chat.sessionId)).toBe("Queued follow-up"));
    await vi.waitFor(() => expect(homeLaunches.record(id)).toBeUndefined());

    // A second retry after clearing does not re-apply.
    updateComposerDocumentDraft(chat, "");
    controller.retry(id);
    await Promise.resolve();
    expect(composerDraftForSession(chat.sessionId)).toBe("");
  });

  it("does not let a late follow-up staging success erase newer user input", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const { controller, handoff } = createControllerFixture();
    const chat = { projectId: "proj-1", sessionId: "sess-race" };

    const id = controller.submit(baseDraft);
    await waitForHomeSubmission(id);
    applyHostState(id, admittedHostState(id, chat.projectId, chat.sessionId));
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Late follow-up" }));

    let releaseStage!: () => void;
    sharedBehavior.mutationGate = new Promise<void>((resolve) => { releaseStage = resolve; });

    handoff(id, chat, "Late follow-up");
    await Promise.resolve();

    // User types newer input while staging is still in flight.
    updateComposerDocumentDraft(chat, "Newer user input");

    // Deferred shared staging now resolves late.
    releaseStage();
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toBeDefined());

    // Newer input is preserved and follow-up remains durable rather than silently dropped.
    expect(composerDraftForSession(chat.sessionId)).toBe("Newer user input");
    expect(homeLaunches.record(id)?.proposedText).toBe("Late follow-up");
  });

  it("never forgets newer edited follow-up on older late success, never blocks replacement on stale rejection, and recovers across reload", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const first = createControllerFixture();
    const chat = { projectId: "proj-1", sessionId: "sess-edit-race" };

    const id = first.controller.submit(baseDraft);
    await waitForHomeSubmission(id);
    applyHostState(id, admittedHostState(id, chat.projectId, chat.sessionId));
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Older follow-up" }));

    // Subcase A: older stage succeeds late after edit() changed proposedText under the same launchId.
    let releaseOlderSuccess!: () => void;
    const enteredA = new Promise<void>((resolve) => { sharedBehavior.onMutationEnter = resolve; });
    sharedBehavior.mutationGate = new Promise<void>((resolve) => { releaseOlderSuccess = resolve; });
    first.handoff(id, chat, "Older follow-up");
    await enteredA;

    vi.mocked(wakeLaunch).mockClear();
    vi.mocked(driveLaunch).mockClear();
    first.controller.edit(id, "Edited replacement");
    expect(wakeLaunch).not.toHaveBeenCalled();
    expect(driveLaunch).not.toHaveBeenCalled();

    releaseOlderSuccess();
    await vi.waitFor(() => expect(composerDraftForSession(chat.sessionId)).toBe("Older follow-up"));
    // Newer outbox content must NOT be forgotten by the older late success!
    expect(homeLaunches.record(id)?.proposedText).toBe("Edited replacement");

    // Subcase B: older stage ("Edited replacement") enters shared mutation, then edit() replaces it before rejection.
    // Gate replacement staging so we can verify durable manifest persistence after the stale rejection and recover across reload.
    updateComposerDocumentDraft(chat, "");
    let releaseOlderFailure!: () => void;
    const enteredB = new Promise<void>((resolve) => { sharedBehavior.onMutationEnter = resolve; });
    sharedBehavior.mutationGate = new Promise<void>((resolve) => { releaseOlderFailure = resolve; });
    sharedBehavior.failNextMutation = true;
    first.controller.retry(id);
    await enteredB;

    let releaseReplacementStage!: () => void;
    const enteredReplacement = new Promise<void>((resolve) => { sharedBehavior.onMutationEnter = resolve; });
    sharedBehavior.mutationGate = new Promise<void>((resolve) => { releaseReplacementStage = resolve; });
    first.controller.edit(id, "Surviving replacement");

    releaseOlderFailure();
    await enteredReplacement;
    await vi.waitFor(async () => {
      const manifest = await outbox.read();
      expect(manifest.launches.find((l) => l.launchId === id)?.proposedText).toBe("Surviving replacement");
    });
    expect(homeLaunches.runtime(id)?.blocker).toBeUndefined();

    // Simulate reload before the in-memory replacement finishes: replacement survives in the manifest and stages without resending.
    vi.mocked(driveLaunch).mockClear();
    reloadWindow(outbox);
    const reloaded = createControllerFixture();
    try {
      await reloaded.controller.load();
      await vi.waitFor(() => expect(composerDraftForSession(chat.sessionId)).toBe("Surviving replacement"));
      await vi.waitFor(() => expect(homeLaunches.record(id)).toBeUndefined());
      expect(driveLaunch).not.toHaveBeenCalledWith(id);
    } finally {
      await endHeldStaging(releaseReplacementStage);
    }
  });

  it("keeps a persisted replacement follow-up blocked and durable across reload when the composer is occupied", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const first = createControllerFixture();
    const chat = { projectId: "proj-1", sessionId: "sess-edit-reload-occupied" };

    const id = first.controller.submit(baseDraft);
    await waitForHomeSubmission(id);
    applyHostState(id, admittedHostState(id, chat.projectId, chat.sessionId));
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Initial follow-up" }));

    let releaseOlderFailure!: () => void;
    const enteredOlder = new Promise<void>((resolve) => { sharedBehavior.onMutationEnter = resolve; });
    sharedBehavior.mutationGate = new Promise<void>((resolve) => { releaseOlderFailure = resolve; });
    sharedBehavior.failNextMutation = true;
    first.handoff(id, chat, "Initial follow-up");
    await enteredOlder;

    let releaseReplacementStage!: () => void;
    const enteredReplacement = new Promise<void>((resolve) => { sharedBehavior.onMutationEnter = resolve; });
    sharedBehavior.mutationGate = new Promise<void>((resolve) => { releaseReplacementStage = resolve; });
    first.controller.edit(id, "Occupied replacement");

    releaseOlderFailure();
    await enteredReplacement;
    await vi.waitFor(async () => {
      const manifest = await outbox.read();
      expect(manifest.launches.find((l) => l.launchId === id)?.proposedText).toBe("Occupied replacement");
    });

    // Occupied composer control: reload must preserve the user's draft and keep the replacement durable.
    vi.mocked(driveLaunch).mockClear();
    reloadWindow(outbox);
    updateComposerDocumentDraft(chat, "User typed draft");
    const reloaded = createControllerFixture();
    try {
      await reloaded.controller.load();
      await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("send_refused"));
      expect(composerDraftForSession(chat.sessionId)).toBe("User typed draft");
      expect(homeLaunches.record(id)?.proposedText).toBe("Occupied replacement");
      expect((await outbox.read()).launches.find((l) => l.launchId === id)?.proposedText).toBe("Occupied replacement");
      expect(driveLaunch).not.toHaveBeenCalledWith(id);
    } finally {
      await endHeldStaging(releaseReplacementStage);
    }
  });

  it("re-stages edited follow-up text after admission when a previous staging attempt was refused", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const { controller, handoff } = createControllerFixture();
    const chat = { projectId: "proj-1", sessionId: "sess-edit-after-admit" };

    const id = controller.submit(baseDraft);
    await waitForHomeSubmission(id);
    applyHostState(id, admittedHostState(id, chat.projectId, chat.sessionId));
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Blocked follow-up" }));

    // Existing composer draft blocks initial follow-up staging.
    updateComposerDocumentDraft(chat, "Existing draft");
    handoff(id, chat, "Blocked follow-up");
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("send_refused"));

    // User clears the composer draft and edits the follow-up: edit() clears the notice AND stages the new text.
    updateComposerDocumentDraft(chat, "");
    controller.edit(id, "Revised follow-up after acceptance");
    await vi.waitFor(() => expect(composerDraftForSession(chat.sessionId)).toBe("Revised follow-up after acceptance"));
    await vi.waitFor(() => expect(homeLaunches.record(id)).toBeUndefined());
  });
});
