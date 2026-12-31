import { bindAppConnection } from "../../platform/connection/app-connection.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import { LycaonApiError } from "../../api/http.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { resetSessionSnapshotReads } from "../../api/session-snapshot-refresh.ts";
import { stubClient, type ClientStubs } from "../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { syncChatPrefsFromSnapshot } from "../../settings/chat/chat-prefs.ts";
import { createNoticeStore } from "../../notices/notice-store.ts";
import { selectSessionNotices } from "../../notices/notice-select.ts";
import { composerDraftForSession, resetComposerDraftsForTests, setComposerDraft } from "../composer/composer-drafts.ts";
import { applyMessageEvent } from "../transcript/projection/message-events.ts";
import { applySessionTranscriptSnapshot } from "./session-transcript-hydrate.ts";
import { setDraftSessionMode, sessionModeView } from "./session-mode-state.ts";
import { upgradeSessionMode } from "./session-mode-upgrade.ts";
import { sendChatPrompt } from "./session-lifecycle.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { Message, PromptAttachmentPart, PromptRequest, Session, SessionTranscriptPage } from "../../api/types.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";
import { deferred, stalledRecents } from "./session-lifecycle-test-fixture.ts";

describe("sendChatPrompt", () => {
  const idle = {
    mode: "agent" as const,
    started: true,
    root_session_id: "sess-1",
    id: "sess-1",
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: "proj-1",
    workspace_path: "/tmp/p",
    posture: "build" as const,
    status: "idle" as const,
    created_at: "t",
    activity_at: "t",
    updated_at: "t",
  };

  function promptClient(overrides: ClientStubs = {}) {
    return stubClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: { operation_id: string }) => ({
        status: "queued" as const,
        operation_id: req.operation_id,
        message_id: "m-1",
        session_revision: 7,
      })),
      getSession: vi.fn().mockResolvedValue(idle),
      getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
      ...overrides,
    });
  }

  it.each([
    ["queued", "hold"],
    ["running", "hold"],
    ["unfamiliar", "hold"],
    ["constructor", "hold"],
    ["complete", "release"],
    ["failed", "reject"],
    ["interrupted", "reject"],
    ["canceled", "reject"],
  ])("handles a %s receipt once and releases only authoritative holds", async (status, disposition) => {
    const store = createAppStore();
    store.actions.setCurrentSession(idle);
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: { operation_id: string }) => ({
        status,
        operation_id: req.operation_id,
        message_id: "m-1",
        session_revision: 7,
      })),
    });
    const send = sendChatPrompt(store, stalledRecents(), async () => client,
      idle.id, idle.project_id, idle.workspace_path, emptyProjects, "Hi");
    if (disposition === "reject") {
      await expect(send).rejects.toThrow();
      expect(store.state.pendingSends[idle.id]?.length ?? 0).toBe(0);
    } else {
      await send;
      expect(store.state.pendingSends[idle.id]?.[0]?.state).toBe("accepted");
    }
    const held = () => store.state.sessionActivity[idle.id]?.promptSubmissions;
    if (disposition === "hold") {
      store.actions.releasePromptSubmissionsThrough(idle.id, 7);
      expect(held()).toMatchObject([{ revision: 7 }]);
      store.actions.releasePromptSubmissionsThrough(idle.id, 8);
    }
    expect(held()).toBeUndefined();
    expect(client.sendPrompt).toHaveBeenCalledOnce();
  });

  it("includes the selected Ask mode even while first-send preparation is pending", async () => {
    syncChatPrefsFromSnapshot();
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ ...idle, started: false });
    const client = promptClient({ getSession: async () => ({ ...idle, mode: "ask", started: true }) });
    const prepared = deferred<LycaonClient>();
    setDraftSessionMode(appStore, "sess-1", "ask");
    const sending = sendChatPrompt(appStore, stalledRecents(), () => prepared.promise,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "How does this work?");
    setDraftSessionMode(appStore, "sess-1", "agent");
    expect(sessionModeView(appStore, "sess-1").admissionPending).toBe(true);
    prepared.resolve(client);
    await sending;
    expect(client.sendPrompt).toHaveBeenCalledWith("sess-1", expect.objectContaining({ mode: "ask" }));
    expect(appStore.state.currentSession).toMatchObject({ mode: "ask", started: true });
  });

  it("carries the Agent upgrade with a retry before PATCH returns", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ ...idle, mode: "ask" });
    const patch = deferred<Session>();
    const client = promptClient({ updateSession: () => patch.promise });
    const upgrade = upgradeSessionMode(appStore, client, "sess-1");
    await sendChatPrompt(appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Try again", undefined, undefined, undefined,
      { recovery: { action: "continue", after_message_id: "last-progress" } });
    expect(client.sendPrompt).toHaveBeenCalledWith("sess-1", expect.objectContaining({
      mode: "agent", recovery: { action: "continue", after_message_id: "last-progress" },
    }));
    expect(sessionModeView(appStore, "sess-1").show).toBe(false);
    patch.resolve(idle);
    await upgrade;
  });

  it("delivers external references through the session send boundary", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const client = promptClient();
    const references = [{ kind: "external-file" as const, project_id: "proj-1", path: "/outside/notes.txt" },
      { kind: "external-folder" as const, project_id: "proj-1", path: "/outside/folder" }];
    await sendChatPrompt(appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Edit these", undefined, references);
    expect(client.sendPrompt).toHaveBeenCalledWith("sess-1", expect.objectContaining({ references }));
  });

  it("sends recovery identity without expanding its visible text", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const client = promptClient();
    const recovery = { action: "continue" as const, after_message_id: "last-progress" };
    await sendChatPrompt(appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Keep going",
      undefined, undefined, undefined, { recovery });
    expect(client.sendPrompt).toHaveBeenCalledWith("sess-1", expect.objectContaining({
      text: "Keep going", recovery,
    }));
  });

  it("seats the prompt and releases the draft before pre-send work resolves", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const client = promptClient();
    const prepared = deferred<LycaonClient>();
    const onPendingSend = vi.fn();

    const sending = sendChatPrompt(
      appStore, stalledRecents(), () => prepared.promise,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi",
      undefined, undefined, undefined, { onPendingSend },
    );

    expect(appStore.state.pendingSends["sess-1"]).toHaveLength(1);
    expect(onPendingSend).toHaveBeenCalledWith("transcript");
    expect(client.sendPrompt).not.toHaveBeenCalled();

    prepared.resolve(client);
    await sending;
    expect(client.sendPrompt).toHaveBeenCalledOnce();
  });

  it.each(["busy", "held", "starting", "submitting"] as const)(
    "puts a prompt directly in the queue while %s, before preparation finishes",
    async (reason) => {
      const appStore = createAppStore();
      appStore.actions.setCurrentSession({ ...idle, status: reason === "busy" ? "busy" : "idle",
        prompt_pending: reason === "starting" });
      if (reason === "held") appStore.actions.setQueueDraft("sess-1", appStore.state.sessionViewEpoch,
        { queue_items: [], hold: true, sending: false, revision: 1 });
      if (reason === "submitting") appStore.actions.addPendingSend("sess-1",
        { kind: "prompt", operationId: "earlier", text: "first", state: "sending" });
      const prepared = deferred<LycaonClient>();
      const onPendingSend = vi.fn();
      const sending = sendChatPrompt(appStore, stalledRecents(), () => prepared.promise,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Next",
        undefined, undefined, undefined, { onPendingSend });
      expect(appStore.state.pendingSends["sess-1"]?.at(-1)).toMatchObject({
        kind: "queued_prompt", text: "Next", state: "sending",
      });
      expect(onPendingSend).toHaveBeenCalledWith("queue");
      prepared.resolve(promptClient());
      await sending;
      expect(appStore.state.pendingSends["sess-1"]?.at(-1)).toMatchObject({
        kind: "queued_prompt", state: "accepted",
      });
    },
  );

  it("removes a pending queue entry when submission fails", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ ...idle, status: "busy" });
    const prepared = deferred<LycaonClient>();
    const sending = sendChatPrompt(appStore, stalledRecents(), () => prepared.promise,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Next");
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.kind).toBe("queued_prompt");
    prepared.resolve(promptClient({ sendPrompt: vi.fn().mockRejectedValue(new Error("Admission failed")) }));
    await expect(sending).rejects.toThrow("Admission failed");
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
  });

  it("allows preparation to establish the initial backend before sending", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const client = promptClient();
    await sendChatPrompt(appStore, stalledRecents(), async () => {
      resetSessionSnapshotReads(appStore.actions);
      appStore.actions.invalidateSessionViewRequests();
      return client;
    }, "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi",
    undefined, undefined, undefined, { shouldSend: (prepared) => prepared === client });
    expect(client.sendPrompt).toHaveBeenCalledOnce();
  });

  it("rejects a prepared client superseded before prompt admission", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const client = promptClient();
    const prepared = deferred<LycaonClient>();
    let current = true;
    const sending = sendChatPrompt(appStore, stalledRecents(), () => prepared.promise,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi",
      undefined, undefined, undefined, { shouldSend: () => current });
    current = false;
    prepared.resolve(client);
    await expect(sending).rejects.toMatchObject({ name: "AbortError" });
    expect(client.sendPrompt).not.toHaveBeenCalled();
    expect(client.getSession).not.toHaveBeenCalled();
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
  });

  it.each(["success", "failure"] as const)("does not continue an old backend prompt after %s", async (outcome) => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const accepted = deferred<Awaited<ReturnType<LycaonClient["sendPrompt"]>>>();
    const client = promptClient({ sendPrompt: vi.fn(() => accepted.promise) });
    const sending = sendChatPrompt(appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi");
    await vi.waitFor(() => expect(client.sendPrompt).toHaveBeenCalledOnce());
    resetSessionSnapshotReads(appStore.actions);
    appStore.actions.holdPromptSubmission("sess-1", "newer-backend-prompt");
    if (outcome === "failure") {
      accepted.reject(new Error("old send failed"));
      await expect(sending).rejects.toThrow("old send failed");
    } else {
      const sentOperationId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id ?? "";
      accepted.resolve({ status: "queued", operation_id: sentOperationId, message_id: "m-1", session_revision: 7 });
      await sending;
    }
    expect(appStore.state.sessionActivity["sess-1"]?.promptSubmissions).toContainEqual({ id: "newer-backend-prompt" });
    expect(client.getSession).not.toHaveBeenCalled();
    expect(client.getActiveWorkflowRun).not.toHaveBeenCalled();
  });

  it("keeps newer host activity when an earlier prompt request fails", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const accepted = deferred<Awaited<ReturnType<LycaonClient["sendPrompt"]>>>();
    const client = promptClient({
      sendPrompt: vi.fn(() => accepted.promise),
      getSession: vi.fn(() => new Promise<Session>(() => undefined)),
    });
    const sending = sendChatPrompt(appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi");
    await vi.waitFor(() => expect(client.sendPrompt).toHaveBeenCalledOnce());
    appStore.actions.setLLMCallStatus({
      session_id: "sess-1", call_id: "new-call", status: "active",
      provider: "mock", model: "mock", tokens: {},
    });
    accepted.reject(new Error("old prompt request failed"));
    await expect(sending).rejects.toThrow("old prompt request failed");
    // The failed request releases only its own submission.
    expect(appStore.state.sessionActivity["sess-1"]?.llmTurn).toMatchObject({ callId: "new-call", status: "active" });
    expect(appStore.state.sessionActivity["sess-1"]?.promptSubmissions).toBeUndefined();
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
  });

  it("retains accepted background sends after navigation on the same backend", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const accepted = deferred<Awaited<ReturnType<LycaonClient["sendPrompt"]>>>();
    const client = promptClient({ sendPrompt: vi.fn(() => accepted.promise) });
    const sending = sendChatPrompt(appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi");
    await vi.waitFor(() => expect(client.sendPrompt).toHaveBeenCalledOnce());
    appStore.actions.setCurrentSession({ ...idle, id: "sess-2" });
    const sentOperationId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id ?? "";
    accepted.resolve({ status: "queued", operation_id: sentOperationId, message_id: "m-1", session_revision: 7 });
    await sending;
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.state).toBe("accepted");
    expect(appStore.state.currentSession?.id).toBe("sess-2");
  });

  it.each([
    ["mismatched", "00000000-0000-4000-8000-000000000099"],
    ["missing", undefined],
  ])("rejects a prompt receipt with a %s operation_id without admitting or holding it", async (_label, returnedOpId) => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const client = promptClient({
      sendPrompt: vi.fn().mockResolvedValue({
        status: "queued",
        ...(returnedOpId !== undefined ? { operation_id: returnedOpId } : {}),
        message_id: "m-wrong",
        session_revision: 7,
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi",
      ),
    ).rejects.toThrow(/operation_id/i);

    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(appStore.state.sessionActivity["sess-1"]?.promptSubmissions).toBeUndefined();
  });

  it("retracts the seat and reports when pre-send work fails", async () => {
    const notices = createNoticeStore();
    bindAppConnection(connectionServicesFixture({ notices: notices }));
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), () => Promise.reject(new Error("offline")),
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi",
      ),
    ).rejects.toThrow("offline");

    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(selectSessionNotices(notices.index(), "sess-1")).toHaveLength(1);
  });

  it("settles on host acceptance without waiting for recents or the status refresh", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const client = promptClient({
      getSession: vi.fn(() => new Promise<Session>(() => undefined)),
    });
    const recents = stalledRecents();

    await sendChatPrompt(
      appStore, recents, async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Hi",
    );

    expect(client.sendPrompt).toHaveBeenCalledOnce();
    expect(recents.recordSessionActivity).toHaveBeenCalledWith({
      projectId: "proj-1",
      sessionId: "sess-1",
    });
    expect(client.getSession).toHaveBeenCalledWith("sess-1");
  });

  it("reports /exit post-mutation refresh failure via notice reporter without rejecting the send", async () => {
    const notices = createNoticeStore();
    bindAppConnection(connectionServicesFixture({ notices }));
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const activeRun = {
      id: "run-1",
      session_id: "sess-1",
      workflow_id: "implement",
      workflow_version: "1.0.0",
      revision: 1,
      attach_policy: "session_create" as const,
      status: "running" as const,
      current_phase: "boot",
      created_at: "t",
      updated_at: "t",
    };
    appStore.actions.setWorkflowState("sess-1", appStore.state.sessionViewEpoch, {
      activeWorkflowRun: activeRun,
      workflowRuns: [activeRun],
      workflowCatalog: [],
      blueprints: [],
    });
    const exitWorkflowRun = vi.fn().mockResolvedValue({ ...activeRun, status: "complete" as const });
    const getActiveWorkflowRun = vi.fn().mockRejectedValue(new Error("refresh offline"));
    const client = promptClient({
      exitWorkflowRun,
      getActiveWorkflowRun,
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "/exit",
      ),
    ).resolves.toEqual({ consumed: "text-only" });

    expect(exitWorkflowRun).toHaveBeenCalledOnce();
    expect(getActiveWorkflowRun).toHaveBeenCalledTimes(2);
    expect(selectSessionNotices(notices.index(), "sess-1")).toHaveLength(1);
  });

  it("retries once with the same operation_id when the host stored the prompt but the answer was lost", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const stored = new Map<string, PromptRequest>();
    const seenOperationIds: string[] = [];
    let loseNext = true;
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        seenOperationIds.push(req.operation_id);
        if (!stored.has(req.operation_id)) stored.set(req.operation_id, req);
        if (loseNext) {
          loseNext = false;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Ship the release",
    );

    expect(stored.size).toBe(1);
    expect(seenOperationIds).toHaveLength(2);
    expect(seenOperationIds[0]).toBe(seenOperationIds[1]);
    expect(appStore.state.pendingSends["sess-1"]?.[0]).toMatchObject({
      operationId: seenOperationIds[0],
      state: "accepted",
    });
  });

  it("retries once with the same operation_id when the host never received the first request", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const stored = new Map<string, PromptRequest>();
    const seenOperationIds: string[] = [];
    let dropBeforeHost = true;
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        seenOperationIds.push(req.operation_id);
        if (dropBeforeHost) {
          dropBeforeHost = false;
          throw new BackendTransportError(new TypeError("Connection reset"), "reachable");
        }
        if (!stored.has(req.operation_id)) stored.set(req.operation_id, req);
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Run tests",
    );

    expect(stored.size).toBe(1);
    expect(seenOperationIds).toHaveLength(2);
    expect(seenOperationIds[0]).toBe(seenOperationIds[1]);
    expect(appStore.state.pendingSends["sess-1"]?.[0]).toMatchObject({
      operationId: seenOperationIds[0],
      state: "accepted",
    });
  });

  it.each([
    ["mismatched", "00000000-0000-4000-8000-000000000099"],
    ["missing", undefined],
  ])("retries once with the same operation_id when the first receipt carries a %s operation_id", async (_label, badId) => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const stored = new Map<string, PromptRequest>();
    const seenOperationIds: string[] = [];
    let corruptFirst = true;
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        seenOperationIds.push(req.operation_id);
        if (!stored.has(req.operation_id)) stored.set(req.operation_id, req);
        if (corruptFirst) {
          corruptFirst = false;
          return {
            status: "queued" as const,
            ...(badId !== undefined ? { operation_id: badId } : {}),
            message_id: "m-wrong",
            session_revision: 7,
          };
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Check status",
    );

    expect(stored.size).toBe(1);
    expect(seenOperationIds).toHaveLength(2);
    expect(seenOperationIds[0]).toBe(seenOperationIds[1]);
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.state).toBe("accepted");
  });

  it("reuses the same operation_id when resending unchanged text and attachments after two transport failures", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const stored = new Map<string, PromptRequest>();
    const seenOperationIds: string[] = [];
    let remainingFailures = 2;
    const attachment: PromptAttachmentPart = { blob_id: "a".repeat(64) };
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        seenOperationIds.push(req.operation_id);
        if (!stored.has(req.operation_id)) stored.set(req.operation_id, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Keep this exact prompt", [attachment],
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(seenOperationIds).toHaveLength(2);
    expect(seenOperationIds[0]).toBe(seenOperationIds[1]);

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Keep this exact prompt", [attachment],
    );

    expect(stored.size).toBe(1);
    expect(seenOperationIds).toHaveLength(3);
    expect(seenOperationIds[2]).toBe(seenOperationIds[0]);
    expect(appStore.state.pendingSends["sess-1"]?.[0]).toMatchObject({
      operationId: seenOperationIds[0],
      state: "accepted",
    });
  });

  it("generates a new operation_id when text changes after two transport failures", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const stored = new Map<string, PromptRequest>();
    const seenOperationIds: string[] = [];
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        seenOperationIds.push(req.operation_id);
        if (!stored.has(req.operation_id)) stored.set(req.operation_id, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Original text",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Edited text",
    );

    expect(stored.size).toBe(2);
    expect(seenOperationIds).toHaveLength(3);
    expect(seenOperationIds[2]).not.toBe(seenOperationIds[0]);
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.state).toBe("accepted");
  });

  it("generates a new operation_id when attachments change after two transport failures", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const stored = new Map<string, PromptRequest>();
    const seenOperationIds: string[] = [];
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        seenOperationIds.push(req.operation_id);
        if (!stored.has(req.operation_id)) stored.set(req.operation_id, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Same text", [{ blob_id: "a".repeat(64) }],
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Same text", [{ blob_id: "b".repeat(64) }],
    );

    expect(stored.size).toBe(2);
    expect(seenOperationIds).toHaveLength(3);
    expect(seenOperationIds[2]).not.toBe(seenOperationIds[0]);
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.state).toBe("accepted");
  });

  it("treats a 4xx host refusal as an immediate refusal without retrying or reusing operation_id", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const seenOperationIds: string[] = [];
    let refuseFirst = true;
    const client = promptClient({
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        seenOperationIds.push(req.operation_id);
        if (refuseFirst) {
          refuseFirst = false;
          throw new LycaonApiError("Invalid prompt", 400, "invalid_request");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Refused prompt",
      ),
    ).rejects.toBeInstanceOf(LycaonApiError);

    expect(seenOperationIds).toHaveLength(1);
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(appStore.state.sessionActivity["sess-1"]?.promptSubmissions).toBeUndefined();

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Refused prompt",
    );

    expect(seenOperationIds).toHaveLength(2);
    expect(seenOperationIds[1]).not.toBe(seenOperationIds[0]);
  });

  function idempotentHost() {
    const stored = new Map<string, { sessionId: string; body: string; req: PromptRequest }>();
    const requests: { sessionId: string; req: PromptRequest }[] = [];
    const admit = (sessionId: string, req: PromptRequest) => {
      requests.push({ sessionId, req });
      const body = JSON.stringify(req);
      const existing = stored.get(req.operation_id);
      if (existing) {
        if (existing.sessionId !== sessionId || existing.body !== body) {
          throw new LycaonApiError(
            "this operation_id was already used for a different prompt",
            409,
            "idempotency_conflict",
          );
        }
        return existing.req;
      }
      stored.set(req.operation_id, { sessionId, body, req });
      return req;
    };
    return { stored, requests, admit };
  }

  function userRow(id: string, text: string, ord = 1): Message {
    return {
      id,
      role: "user",
      origin: "user",
      authority: "user",
      trust_tier: "trusted",
      content: text,
      seq: ord,
      ord,
      created_at: "2026-12-30T00:00:00Z",
    };
  }

  it("drops the kept id and clears an unchanged restored draft when the message arrives via event", async () => {
    resetComposerDraftsForTests();
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    const firstOpId = host.requests[0]!.req.operation_id;
    // Simulate composer restoring the failed draft.
    setComposerDraft("sess-1", "continue");

    applyMessageEvent(appStore, {
      session_id: "sess-1",
      message: userRow(firstOpId, "continue", 1),
    } as Parameters<typeof applyMessageEvent>[1]);

    expect(composerDraftForSession("sess-1")).toBe("");

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    expect(host.stored.size).toBe(2);
    expect(host.requests[2]!.req.operation_id).not.toBe(firstOpId);
  });

  it("drops the kept id without clearing a user-edited draft when the message arrives via event", async () => {
    resetComposerDraftsForTests();
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    const firstOpId = host.requests[0]!.req.operation_id;
    setComposerDraft("sess-1", "new draft typed by user");

    applyMessageEvent(appStore, {
      session_id: "sess-1",
      message: userRow(firstOpId, "continue", 1),
    } as Parameters<typeof applyMessageEvent>[1]);

    expect(composerDraftForSession("sess-1")).toBe("new draft typed by user");

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    expect(host.stored.size).toBe(2);
    expect(host.requests[2]!.req.operation_id).not.toBe(firstOpId);
  });

  it("drops the kept id and clears an unchanged restored draft when the message arrives via transcript load", async () => {
    resetComposerDraftsForTests();
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    const firstOpId = host.requests[0]!.req.operation_id;
    setComposerDraft("sess-1", "continue");

    const transcript: SessionTranscriptPage = {
      messages: [userRow(firstOpId, "continue", 1)],
      watermark: 1,
      ord_bounds: { min_ord: 1, max_ord: 1 },
      turn_clocks: {},
      turn_loads: {},
    } as unknown as SessionTranscriptPage;

    await applySessionTranscriptSnapshot(
      appStore, client, "sess-1", "/tmp/p", transcript, emptyProjects,
    );

    expect(composerDraftForSession("sess-1")).toBe("");

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    expect(host.stored.size).toBe(2);
    expect(host.requests[2]!.req.operation_id).not.toBe(firstOpId);
  });

  it("reuses the kept request including its original mode when the first prompt of a chat starts in between", async () => {
    syncChatPrefsFromSnapshot();
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ ...idle, started: false });
    setDraftSessionMode(appStore, "sess-1", "ask");
    const host = idempotentHost();
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "How does this work?",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    expect(host.requests[0]!.req.mode).toBe("ask");
    // The chat became started on the host in between presses.
    appStore.actions.setCurrentSession({ ...idle, mode: "ask", started: true });

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "How does this work?",
    );

    expect(host.stored.size).toBe(1);
    expect(host.requests).toHaveLength(3);
    expect(host.requests[2]!.req.operation_id).toBe(host.requests[0]!.req.operation_id);
    expect(host.requests[2]!.req.mode).toBe("ask");
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.state).toBe("accepted");
  });

  it("keeps the operation_id across a reconnect so resending unchanged text replays instead of duplicating", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    const firstInFlight = deferred<Awaited<ReturnType<LycaonClient["sendPrompt"]>>>();
    let firstAttempt = true;
    const client = promptClient({
      sendPrompt: vi.fn((sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (firstAttempt) {
          firstAttempt = false;
          return firstInFlight.promise;
        }
        return Promise.resolve({
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        });
      }),
    });

    const firstSend = sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Reconnect test",
    );
    await vi.waitFor(() => expect(host.requests).toHaveLength(1));

    // Connection drops and reconnects (new backend generation).
    resetSessionSnapshotReads(appStore.actions);
    appStore.actions.invalidateSessionViewRequests();
    firstInFlight.reject(new BackendTransportError(new TypeError("Connection closed"), "unreachable"));
    await expect(firstSend).rejects.toBeInstanceOf(BackendTransportError);

    // No immediate automatic retry after connection change, but id is kept for resend.
    expect(host.requests).toHaveLength(1);

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Reconnect test",
    );

    expect(host.stored.size).toBe(1);
    expect(host.requests).toHaveLength(2);
    expect(host.requests[1]!.req.operation_id).toBe(host.requests[0]!.req.operation_id);
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.state).toBe("accepted");
  });

  it.each([
    ["502 Bad Gateway", () => new LycaonApiError("Bad Gateway", 502, "internal_error", { retryable: true })],
    ["503 Service Unavailable", () => new LycaonApiError("Unavailable", 503, "attachment_unavailable", { retryable: true })],
    ["504 Gateway Timeout", () => new LycaonApiError("Gateway Timeout", 504, "internal_error", { retryable: true })],
    ["500 Internal Server Error", () => new LycaonApiError("Internal", 500, "internal_error")],
    ["unreadable response", () => new SyntaxError("Unexpected end of JSON input")],
  ])("keeps the operation_id for manual resend after %s without immediate automatic retry", async (_label, makeError) => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let failFirst = true;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (failFirst) {
          failFirst = false;
          throw makeError();
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Gateway drop",
      ),
    ).rejects.toThrow();

    // Immediate automatic retry stays only for BackendTransportError and mismatched receipt.
    expect(host.requests).toHaveLength(1);

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Gateway drop",
    );

    expect(host.stored.size).toBe(1);
    expect(host.requests).toHaveLength(2);
    expect(host.requests[1]!.req.operation_id).toBe(host.requests[0]!.req.operation_id);
    expect(appStore.state.pendingSends["sess-1"]?.[0]?.state).toBe("accepted");
  });

  it("rejects a mismatched receipt operation_id even when immediate retry is no longer allowed", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    let allowSend = true;
    const inFlight = deferred<Awaited<ReturnType<LycaonClient["sendPrompt"]>>>();
    const client = promptClient({
      sendPrompt: vi.fn(() => inFlight.promise),
    });

    const sending = sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Check receipt always",
      undefined, undefined, undefined,
      { shouldSend: () => allowSend },
    );
    await vi.waitFor(() => expect(client.sendPrompt).toHaveBeenCalledOnce());

    // Immediate retry becomes disallowed while still on the same backend.
    allowSend = false;
    inFlight.resolve({
      status: "queued",
      operation_id: "00000000-0000-4000-8000-000000000099",
      message_id: "m-wrong",
      session_revision: 7,
    });

    await expect(sending).rejects.toThrow(/operation_id/i);
    expect(client.sendPrompt).toHaveBeenCalledOnce();
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(appStore.state.sessionActivity["sess-1"]?.promptSubmissions).toBeUndefined();
  });

  it("gives a second chat with the same text its own operation_id without disturbing the first chat's kept id", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let failFirstSession = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (sessionId === "sess-1" && failFirstSession > 0) {
          failFirstSession -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    const sess1OpId = host.requests[0]!.req.operation_id;

    // Second chat sends the same text: must get its own operation_id.
    appStore.actions.setCurrentSession({ ...idle, id: "sess-2" });
    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-2", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    const sess2OpId = host.requests[2]!.req.operation_id;
    expect(sess2OpId).not.toBe(sess1OpId);

    // First chat resends unchanged text: still reuses its kept operation_id.
    appStore.actions.setCurrentSession(idle);
    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    expect(host.stored.size).toBe(2);
    expect(host.requests[3]!.req.operation_id).toBe(sess1OpId);
  });

  it("treats a failed send as accepted with no error or kept id when its echo already arrived", async () => {
    const notices = createNoticeStore();
    bindAppConnection(connectionServicesFixture({ notices }));
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    const inFlight = deferred<Awaited<ReturnType<LycaonClient["sendPrompt"]>>>();
    let firstAttempt = true;
    const client = promptClient({
      sendPrompt: vi.fn((sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (firstAttempt) {
          firstAttempt = false;
          return inFlight.promise;
        }
        return Promise.resolve({
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        });
      }),
    });

    const sending = sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );
    await vi.waitFor(() => expect(host.requests).toHaveLength(1));

    const firstOpId = host.requests[0]!.req.operation_id;
    applyMessageEvent(appStore, {
      session_id: "sess-1",
      message: userRow(firstOpId, "continue", 1),
    } as Parameters<typeof applyMessageEvent>[1]);

    inFlight.reject(new BackendTransportError(new TypeError("Load failed"), "reachable"));
    await expect(sending).resolves.toBeUndefined();

    expect(host.requests).toHaveLength(1);
    expect(selectSessionNotices(notices.index(), "sess-1")).toHaveLength(0);
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(appStore.state.sessionActivity["sess-1"]?.promptSubmissions).toBeUndefined();

    // Nothing was kept: sending the same text again starts a fresh prompt.
    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );
    expect(host.stored.size).toBe(2);
    expect(host.requests[1]!.req.operation_id).not.toBe(firstOpId);
  });

  it("treats a waiting resend as accepted when its echo arrives before submission", async () => {
    const notices = createNoticeStore();
    bindAppConnection(connectionServicesFixture({ notices }));
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    const firstOpId = host.requests[0]!.req.operation_id;
    const prepared = deferred<LycaonClient>();
    const resending = sendChatPrompt(
      appStore, stalledRecents(), () => prepared.promise,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    // Echo arrives while the resend is still waiting on pre-send preparation.
    applyMessageEvent(appStore, {
      session_id: "sess-1",
      message: userRow(firstOpId, "continue", 1),
    } as Parameters<typeof applyMessageEvent>[1]);

    prepared.resolve(client);
    await expect(resending).resolves.toBeUndefined();

    expect(host.requests).toHaveLength(2);
    expect(host.stored.size).toBe(1);
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(selectSessionNotices(notices.index(), "sess-1")).toHaveLength(1);
  });

  it("remembers an echo for a closed chat so resending later starts a new prompt", async () => {
    resetComposerDraftsForTests();
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    const firstOpId = host.requests[0]!.req.operation_id;
    setComposerDraft("sess-1", "continue");

    // User switches away so sess-1 is not currently open when the echo arrives.
    appStore.actions.setCurrentSession({ ...idle, id: "sess-2" });
    applyMessageEvent(appStore, {
      session_id: "sess-1",
      message: userRow(firstOpId, "continue", 1),
    } as Parameters<typeof applyMessageEvent>[1]);

    expect(composerDraftForSession("sess-1")).toBe("");

    // Return to sess-1 without loading its transcript and send "continue" again.
    appStore.actions.setCurrentSession(idle);
    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    expect(host.stored.size).toBe(2);
    expect(host.requests[2]!.req.operation_id).not.toBe(firstOpId);
  });

  it("notices when a resend replays already-completed work instead of showing it as newly sent", async () => {
    const notices = createNoticeStore();
    bindAppConnection(connectionServicesFixture({ notices }));
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    const host = idempotentHost();
    let remainingFailures = 2;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        return {
          status: "complete" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    await sendChatPrompt(
      appStore, stalledRecents(), async () => client,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "continue",
    );

    expect(host.stored.size).toBe(1);
    expect(appStore.state.pendingSends["sess-1"]).toBeUndefined();
    expect(
      selectSessionNotices(notices.index(), "sess-1").some(
        (n) => n.message === "This message had already arrived",
      ),
    ).toBe(true);
  });

  it("admits and confirms the kept request's mode when draft mode changed in between", async () => {
    syncChatPrefsFromSnapshot();
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({ ...idle, started: false });
    setDraftSessionMode(appStore, "sess-1", "ask");
    const host = idempotentHost();
    let remainingFailures = 2;
    let started = false;
    const client = promptClient({
      sendPrompt: vi.fn(async (sessionId: string, req: PromptRequest) => {
        host.admit(sessionId, req);
        if (remainingFailures > 0) {
          remainingFailures -= 1;
          throw new BackendTransportError(new TypeError("Load failed"), "reachable");
        }
        started = true;
        return {
          status: "queued" as const,
          operation_id: req.operation_id,
          message_id: req.operation_id,
          session_revision: 7,
        };
      }),
      getSession: vi.fn(async () => ({ ...idle, mode: started ? "ask" as const : "agent" as const, started })),
    });

    await expect(
      sendChatPrompt(
        appStore, stalledRecents(), async () => client,
        "sess-1", "proj-1", "/tmp/p", emptyProjects, "Explain this module",
      ),
    ).rejects.toBeInstanceOf(BackendTransportError);

    // User switches the draft mode before resending the unchanged prompt.
    setDraftSessionMode(appStore, "sess-1", "agent");
    const prepared = deferred<LycaonClient>();
    const resending = sendChatPrompt(
      appStore, stalledRecents(), () => prepared.promise,
      "sess-1", "proj-1", "/tmp/p", emptyProjects, "Explain this module",
    );

    // While pending, the admitted mode reflects the kept request ("ask"), not "agent".
    expect(sessionModeView(appStore, "sess-1")).toMatchObject({
      mode: "ask",
      admissionPending: true,
    });

    prepared.resolve(client);
    await resending;

    expect(host.stored.size).toBe(1);
    expect(host.requests[2]!.req.mode).toBe("ask");
    expect(appStore.state.currentSession).toMatchObject({ mode: "ask", started: true });
  });
});
