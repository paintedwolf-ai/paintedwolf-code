import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createStore } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import type { HomeStart, PromptRequest, SessionMode } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { LycaonClient } from "../../api/client.ts";
import { importExternalAttachment } from "../../platform/files/external-attachment-import.ts";
import { configureLaunchDriver, driveLaunch, haltLaunch, wakeLaunch } from "./home-launch-driver.ts";
import { applyHostState, homeLaunches, rememberHost, saveComposition, setForegroundLaunch, stageLaunchBytes, submitHomeLaunch, updateLaunch } from "./home-launches.ts";
import { APP_SCOPE, noticeScopeKey } from "../../notices/notice-scope.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { flushHomeLaunchWrites, resetHomeLaunchesForTest } from "../../test/home-launch-fixture.ts";
import { memoryHomeOutbox } from "./home-outbox-memory.ts";
import type { LaunchChip, LaunchRecord } from "./home-launch-model.ts";

vi.mock("../../platform/files/external-attachment-import.ts", () => ({
  importExternalAttachment: vi.fn(),
}));

const PROJECT = "11111111-1111-4111-8111-111111111111";
const SESSION = "22222222-2222-4222-8222-222222222222";

/** A host that binds a launch on its first read and admits only its current operation. */
class FakeHost {
  phase: HomeStart["phase"] = "reserved";
  revision = 0;
  reserved = false;
  operation = "";
  admitted = false;
  sessionStatus: HomeStart["session_status"] = "idle";
  prompts: PromptRequest[] = [];
  puts = 0;
  loseNextPromptReply = false;

  view(launchId: string): HomeStart {
    const bound = this.phase === "session_bound" || (this.reserved && this.phase !== "reserved");
    return {
      launch_id: launchId,
      phase: this.phase,
      revision: this.revision,
      ...(bound || (this.phase === "stopped" && this.reserved) ? { project_id: PROJECT, session_id: SESSION, session_status: this.sessionStatus } : {}),
      first_prompt: { operation_id: this.operation || launchId, admitted: this.admitted, ...(this.admitted ? { status: "queued" as const } : {}) },
    };
  }

  client(): LycaonClient {
    return stubClient({
      getHomeStartCapabilities: vi.fn(async () => ({ protocol_version: 1, store_id: "store-1", person_id: "person-1" })),
      reserveHomeStart: vi.fn(async (launchId: string) => {
        this.puts++;
        if (!this.reserved && this.phase !== "stopped") {
          this.reserved = true;
          this.operation ||= launchId;
          this.revision++;
        }
        return this.view(launchId);
      }),
      getHomeStart: vi.fn(async (launchId: string) => {
        if (this.reserved && this.phase === "reserved") {
          this.phase = "session_bound";
          this.revision++;
        }
        return this.view(launchId);
      }),
      stopHomeStart: vi.fn(async (launchId: string) => {
        if (!this.admitted) { this.phase = "stopped"; this.revision++; }
        return this.view(launchId);
      }),
      reissueHomeStartFirstPrompt: vi.fn(async (launchId: string, req: { operation_id: string; replacement_operation_id: string }) => {
        if (this.admitted) throw new LycaonApiError("admitted", 409, "home_start_admitted");
        if (req.operation_id !== this.operation) throw new LycaonApiError("stale", 409, "home_start_conflict");
        this.operation = req.replacement_operation_id;
        this.revision++;
        return this.view(launchId);
      }),
      sendPrompt: vi.fn(async (_sessionId: string, req: PromptRequest) => {
        if (req.operation_id !== this.operation || this.phase === "stopped") {
          throw new LycaonApiError("closed", 409, "home_start_closed");
        }
        if (!this.admitted) {
          this.prompts.push(req);
          this.admitted = true;
          this.revision++;
        }
        if (this.loseNextPromptReply) {
          this.loseNextPromptReply = false;
          throw new TypeError("Load failed");
        }
        return { status: "queued", operation_id: req.operation_id, message_id: req.operation_id, session_revision: 1 };
      }),
      uploadAttachment: vi.fn(async (_projectId: string, filename: string, mime: string) => ({
        blob_id: "b".repeat(64), filename, mime, kind: "text", bytes: 4,
      })),
    }) as LycaonClient;
  }
}

let host: FakeHost;
let client: LycaonClient | null;
let reconnect: () => void;
const handoffs: { launchId: string; sessionId: string; followUp?: string }[] = [];

beforeEach(() => {
  resetHomeLaunchesForTest(memoryHomeOutbox());
  vi.mocked(importExternalAttachment).mockReset();
  host = new FakeHost();
  client = host.client();
  handoffs.length = 0;
  configureLaunchDriver({
    client: () => client,
    onConnectionChange: (listener) => { reconnect = listener; return () => undefined; },
    handoff: (launchId, chat, followUp) => handoffs.push({ launchId, sessionId: chat.sessionId, ...(followUp ? { followUp } : {}) }),
    sleep: async () => undefined,
  });
});

afterEach(() => {
  for (const record of homeLaunches.pending()) haltLaunch(record.launchId);
});

function launch(text: string, chips: LaunchChip[] = [], mode: SessionMode = "agent"): string {
  return submitHomeLaunch(
    { text, mode, chips, compositionId: crypto.randomUUID(), compositionRevision: 1 },
    () => undefined,
  );
}

describe("home launch driver", () => {
  it.each(["agent", "ask"] as const)("reserves and sends the exact %s idea once before handoff", async (mode) => {
    const id = launch("Build a tic tac game with AI I can beat", [], mode);
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.puts).toBe(1);
    expect(client?.reserveHomeStart).toHaveBeenCalledExactlyOnceWith(id, { choices: { mode } });
    expect(host.prompts).toEqual([
      expect.objectContaining({ operation_id: id, text: "Build a tic tac game with AI I can beat", mode }),
    ]);
  });

  it("sends after the bound chat becomes ready at the same Home revision", async () => {
    const id = launch("Wait until the chat is ready");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 3;
    host.sessionStatus = "preparing";
    applyHostState(id, host.view(id));

    host.sessionStatus = "idle";
    applyHostState(id, host.view(id));
    expect(homeLaunches.record(id)?.hostState).toMatchObject({ revision: 3, session_status: "idle" });
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toHaveLength(1);
  });

  it("recovers a lost prompt reply through the receipt instead of a second turn", async () => {
    host.loseNextPromptReply = true;
    const id = launch("Lost reply");
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
    expect(host.prompts).toHaveLength(1);
  });

  it("checks admission before resending after an uncertain send", async () => {
    const id = launch("Resume me");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.admitted = true;
    host.revision = 3;
    host.prompts.push({ operation_id: id, text: "Resume me" });
    updateLaunch(id, (r) => ({
      ...r,
      sendAttempted: true,
      hostState: { ...host.view(id), first_prompt: { operation_id: id, admitted: false }, revision: 2 },
      firstPrompt: { text: "Resume me", attachmentLabels: [], attachments: [], references: [] },
    }));
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
    expect(host.prompts).toHaveLength(1);
    expect(vi.mocked(client!.sendPrompt)).not.toHaveBeenCalled();
  });

  it("waits offline with the idea kept, then continues on reconnect", async () => {
    client = null;
    const id = launch("Offline idea");
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("engine_offline"));
    expect(homeLaunches.record(id)?.text).toBe("Offline idea");
    client = host.client();
    reconnect();
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
  });

  it("a Stop before the PUT reserves nothing and sends nothing", async () => {
    client = null;
    const id = launch("Never mind");
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("engine_offline"));
    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    client = host.client();
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("stopped"));
    expect(host.puts).toBe(0);
    expect(host.prompts).toEqual([]);
  });

  it("leaves the idea in chat when the engine predates Home starts", async () => {
    client = stubClient({
      getHomeStartCapabilities: vi.fn(async () => { throw new LycaonApiError("missing", 404, "not_found"); }),
      reserveHomeStart: vi.fn(),
    }) as LycaonClient;
    const id = launch("Old engine");
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("host_outdated"));
    expect(vi.mocked(client.reserveHomeStart)).not.toHaveBeenCalled();
  });

  it("never replays into another host without an explicit send", async () => {
    const id = launch("Wrong engine");
    updateLaunch(id, (r) => ({ ...r, expectedHost: { storeId: "store-0", personId: "person-1" } }));
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("destination_changed"));
    expect(host.puts).toBe(0);
    updateLaunch(id, (r) => ({ ...r, destinationAccepted: true }));
    wakeLaunch(id);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
  });

  it("holds the send for a missing file and sends after it is chosen again", async () => {
    const chip: LaunchChip = { kind: "bytes", itemId: crypto.randomUUID(), name: "notes.txt", mime: "text/plain", byteLength: 4, snapshot: "ready" };
    const id = launch("With notes", [chip]);
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("attachments"));
    expect(host.prompts).toEqual([]);
    expect(homeLaunches.record(id)?.chips[0]).toMatchObject({ snapshot: "missing" });

    const replacement = crypto.randomUUID();
    await stageLaunchBytes(replacement, new Blob(["text"], { type: "text/plain" }));
    updateLaunch(id, (r) => ({ ...r, chips: [{ ...chip, itemId: replacement, snapshot: "ready" }] }));
    wakeLaunch(id);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
    expect(host.prompts[0]?.attachments).toHaveLength(1);
  });

  it("replaces an uncertain first prompt before sending the edit", async () => {
    const id = launch("First wording");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 2;
    updateLaunch(id, (r) => ({ ...r, sendAttempted: true, proposedText: "Second wording", hostState: host.view(id) }));
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
    expect(host.prompts).toHaveLength(1);
    expect(host.prompts[0]?.text).toBe("Second wording");
    expect(host.prompts[0]?.operation_id).not.toBe(id);
  });

  it("waits while the bound session is preparing, avoids premature submission, and hands off once ready", async () => {
    const id = launch("Wait for preparing session");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 3;
    host.sessionStatus = "preparing";
    applyHostState(id, host.view(id));

    let releasePoll: (() => void) | undefined;
    let polls = 0;
    const baseClient = host.client();
    const gatedClient = {
      ...baseClient,
      getHomeStart: vi.fn(async (launchId: string) => {
        polls++;
        if (polls === 2) {
          await new Promise<void>((resolve) => {
            releasePoll = resolve;
          });
        }
        return host.view(launchId);
      }),
    } as LycaonClient;
    client = gatedClient;

    void driveLaunch(id);
    await vi.waitFor(() => expect(polls).toBe(2));
    expect(homeLaunches.runtime(id)?.step).toBe("preparing");
    expect(host.prompts).toHaveLength(0);
    expect(handoffs).toHaveLength(0);

    host.sessionStatus = "idle";
    releasePoll?.();

    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
    expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]);
    expect(host.prompts).toHaveLength(1);
  });

  it("blocks without submitting when the bound session enters error, then proceeds after recovery", async () => {
    const id = launch("Handle session error");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 3;
    host.sessionStatus = "error";
    applyHostState(id, host.view(id));

    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("chat_failed"));
    expect(host.prompts).toHaveLength(0);
    expect(handoffs).toHaveLength(0);

    host.sessionStatus = "idle";
    host.revision = 4;
    applyHostState(id, host.view(id));
    wakeLaunch(id);

    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
    expect(host.prompts).toHaveLength(1);
  });

  it("stages both payload and reference for imported documents and only reference for non-document imports", async () => {
    const docChip: LaunchChip = {
      kind: "path",
      itemId: "doc-chip",
      absolutePath: "/external/spec.pdf",
      name: "spec.pdf",
      expected: "document",
      snapshot: "ready",
    };
    vi.mocked(importExternalAttachment).mockResolvedValueOnce({
      blob_id: "c".repeat(64),
      filename: "spec.pdf",
      mime: "application/pdf",
      kind: "document",
      bytes: 128,
    });
    const docLaunch = launch("Read spec", [docChip]);
    void driveLaunch(docLaunch);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));
    expect(host.prompts).toHaveLength(1);
    expect(host.prompts[0]?.attachments).toHaveLength(1);
    expect(host.prompts[0]?.references).toHaveLength(1);

    host = new FakeHost();
    client = host.client();
    const textChip: LaunchChip = {
      kind: "path",
      itemId: "text-chip",
      absolutePath: "/external/notes.pdf",
      name: "notes.pdf",
      expected: "document",
      snapshot: "ready",
    };
    vi.mocked(importExternalAttachment).mockResolvedValueOnce({
      blob_id: "d".repeat(64),
      filename: "notes.pdf",
      mime: "text/plain",
      kind: "text",
      bytes: 64,
    });
    const textLaunch = launch("Read notes", [textChip]);
    void driveLaunch(textLaunch);
    await vi.waitFor(() => expect(handoffs).toHaveLength(2));
    expect(host.prompts).toHaveLength(1);
    expect(host.prompts[0]?.attachments).toBeUndefined();
    expect(host.prompts[0]?.references).toHaveLength(1);
  });

  it("turns an edit made after admission into the chat's next message", async () => {
    const id = launch("Original");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.admitted = true;
    host.revision = 3;
    updateLaunch(id, (r) => ({
      ...r, sendAttempted: true, proposedText: "Follow-up",
      hostState: { ...host.view(id), first_prompt: { operation_id: id, admitted: false }, revision: 2 },
    }));
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION, followUp: "Follow-up" }]));
  });
});

describe("home launch persistence", () => {
  it("persists a Home composition with chips from reactive launch state", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const chip: LaunchChip = {
      kind: "path", itemId: "attachment", absolutePath: "/project/README.md",
      name: "README.md", expected: "document", snapshot: "pending",
    };
    const [record] = createStore({
      id: "edited-idea",
      revision: 2,
      text: "Reopened idea",
      chips: [chip],
      updatedAt: 1,
    });
    await saveComposition(record, null);
    expect(outbox.manifest().composition?.chips).toEqual([chip]);
  });

  it("records the launch and consumes its composition in one write", async () => {
    const outbox = memoryHomeOutbox({
      format: 1, revision: 0, launches: [],
      composition: { id: "composition-1", revision: 4, text: "Saved", chips: [], updatedAt: 1 },
    });
    resetHomeLaunchesForTest(outbox);
    const committed = vi.fn();
    const id = submitHomeLaunch({ text: "Saved", mode: "agent", chips: [], compositionId: "composition-1", compositionRevision: 4 }, committed);
    await vi.waitFor(() => expect(committed).toHaveBeenCalledWith(id));
    await flushHomeLaunchWrites();
    expect(outbox.manifest().launches.map((r) => r.launchId)).toEqual([id]);
    expect(outbox.manifest().composition).toBeUndefined();
    expect(outbox.manifest().foregroundLaunchId).toBe(id);
  });

  it("opens the other window's launch when it consumed the same revision first", async () => {
    const outbox = memoryHomeOutbox({
      format: 1, revision: 1,
      composition: { id: "c", revision: 3, text: "Newer draft", chips: [], updatedAt: 2 },
      launches: [{
        launchId: "winner", localRevision: 1, createdAt: 1, compositionId: "c", compositionRevision: 2,
        text: "Same", mode: "agent", chips: [], intent: "send", promptOperationId: "winner",
      }],
    });
    resetHomeLaunchesForTest(outbox);
    const committed = vi.fn();
    const id = submitHomeLaunch({ text: "Same", mode: "agent", chips: [], compositionId: "c", compositionRevision: 2 }, committed);
    updateLaunch(id, (record) => ({ ...record, text: "Optimistic edit" }));
    void driveLaunch(id);
    await vi.waitFor(() => expect(committed).toHaveBeenCalledExactlyOnceWith("winner"));
    await flushHomeLaunchWrites();
    expect(host.puts).toBe(0);
    expect(homeLaunches.record(id)).toBeUndefined();
    expect(homeLaunches.state.foregroundLaunchId).toBe("winner");
    expect(outbox.manifest().launches.map((record) => record.launchId)).toEqual(["winner"]);
    expect(outbox.manifest().foregroundLaunchId).toBe("winner");
    expect(outbox.manifest().composition).toMatchObject({ revision: 3, text: "Newer draft" });
  });

  it("proceeds from memory and reports when local storage fails", async () => {
    const outbox = memoryHomeOutbox();
    outbox.commit = async () => { throw new Error("disk full"); };
    resetHomeLaunchesForTest(outbox);
    const committed = vi.fn();
    const id = submitHomeLaunch({ text: "Unsaved", mode: "agent", chips: [], compositionId: "c", compositionRevision: 1 }, committed);
    await vi.waitFor(() => expect(committed).toHaveBeenCalledWith(id));
    expect(homeLaunches.runtime(id)).toMatchObject({ save: "failed", saveError: "disk full" });
    expect(homeLaunches.record(id)?.text).toBe("Unsaved");
  });

  it("never writes back a launch another window removed", async () => {
    const outbox = memoryHomeOutbox();
    resetHomeLaunchesForTest(outbox);
    const kept = launch("Kept");
    const removed = launch("Removed elsewhere");
    await vi.waitFor(() => expect(outbox.manifest().launches).toHaveLength(2));
    await flushHomeLaunchWrites();
    const stored = outbox.manifest();
    await outbox.commit({ ...stored, launches: stored.launches.filter((r) => r.launchId !== removed), forgotten: [removed] }, stored.revision);
    updateLaunch(kept, (r) => ({ ...r, text: "Kept, edited" }));
    await flushHomeLaunchWrites();
    expect(outbox.manifest().launches.map((r) => r.launchId)).toEqual([kept]);
    expect(homeLaunches.record(removed)).toBeUndefined();
  });

  it("never lets an older host view replace a newer one", () => {
    const id = launch("Ordered");
    applyHostState(id, { ...host.view(id), phase: "session_bound", revision: 5 });
    applyHostState(id, { ...host.view(id), phase: "reserved", revision: 3 });
    expect(homeLaunches.record(id)?.hostState).toMatchObject({ phase: "session_bound", revision: 5 });
  });

  it("waits in preparing until the bound session becomes idle and then sends", async () => {
    const id = launch("Wait while preparing");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 3;
    host.sessionStatus = "preparing";
    applyHostState(id, host.view(id));

    let polls = 0;
    const baseGet = client!.getHomeStart;
    client!.getHomeStart = vi.fn(async (launchId: string) => {
      polls++;
      if (polls === 2) {
        host.sessionStatus = "idle";
        host.revision++;
      }
      return baseGet(launchId);
    });

    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(polls).toBeGreaterThanOrEqual(2);
    expect(host.prompts).toHaveLength(1);
  });

  it("blocks with chat_failed when the bound session reports error", async () => {
    const id = launch("Session failed");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 3;
    host.sessionStatus = "error";
    applyHostState(id, host.view(id));

    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "chat_failed" }));
    expect(host.prompts).toHaveLength(0);
  });

  it("does not issue sendPrompt when stopped while capabilities read is held after firstPrompt preparation", async () => {
    let capCalls = 0;
    let releaseCap3!: () => void;
    let cap3Held!: () => void;
    const cap3HeldPromise = new Promise<void>((resolve) => { cap3Held = resolve; });
    const cap3Gate = new Promise<void>((resolve) => { releaseCap3 = resolve; });

    let releaseStop!: () => void;
    let stopStarted!: () => void;
    const stopStartedPromise = new Promise<void>((resolve) => { stopStarted = resolve; });
    const stopGate = new Promise<void>((resolve) => { releaseStop = resolve; });

    const baseCap = client!.getHomeStartCapabilities;
    client!.getHomeStartCapabilities = vi.fn(async () => {
      capCalls++;
      if (capCalls === 3) {
        cap3Held();
        await cap3Gate;
      }
      return baseCap();
    });

    const baseStop = client!.stopHomeStart;
    client!.stopHomeStart = vi.fn(async (launchId: string) => {
      stopStarted();
      await stopGate;
      return baseStop(launchId);
    });

    const id = launch("Stop before admission");
    void driveLaunch(id);

    await cap3HeldPromise;
    expect(homeLaunches.record(id)?.firstPrompt?.text).toBe("Stop before admission");
    expect(homeLaunches.record(id)?.sendAttempted).toBeFalsy();
    expect(host.prompts).toHaveLength(0);

    // Mirror controller stop(): record stop intent, abort old driver, start replacement stop driver.
    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);
    await stopStartedPromise;

    // Release old aborted driver capabilities while stop acknowledgement is still delayed.
    releaseCap3();
    for (let i = 0; i < 20; i++) await Promise.resolve();

    expect(host.prompts).toHaveLength(0);
    expect(client!.sendPrompt).not.toHaveBeenCalled();
    expect(homeLaunches.record(id)?.sendAttempted).toBeFalsy();
    expect(homeLaunches.runtime(id)?.blocker).toBeUndefined();

    // Release stop acknowledgement: replacement driver stays intact and reaches stopped blocker.
    releaseStop();
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" }));
    expect(host.prompts).toHaveLength(0);
    expect(handoffs).toHaveLength(0);
  });

  it("aborts retry backoff without issuing a retry sendPrompt or reporting a stale error", async () => {
    let sleepStarted!: () => void;
    let releaseSleep!: () => void;
    const sleepStartedPromise = new Promise<void>((resolve) => { sleepStarted = resolve; });
    const sleepGate = new Promise<void>((resolve) => { releaseSleep = resolve; });

    let stopStarted!: () => void;
    let releaseStop!: () => void;
    const stopStartedPromise = new Promise<void>((resolve) => { stopStarted = resolve; });
    const stopGate = new Promise<void>((resolve) => { releaseStop = resolve; });

    configureLaunchDriver({
      client: () => client,
      onConnectionChange: (listener) => { reconnect = listener; return () => undefined; },
      handoff: (launchId, chat, followUp) => handoffs.push({ launchId, sessionId: chat.sessionId, ...(followUp ? { followUp } : {}) }),
      sleep: async (_ms, signal) => {
        sleepStarted();
        await Promise.race([
          sleepGate,
          new Promise<void>((resolve) => { signal.addEventListener("abort", () => resolve(), { once: true }); }),
        ]);
      },
    });

    let sendCalls = 0;
    client!.sendPrompt = vi.fn(async () => {
      sendCalls++;
      throw new TypeError("Load failed");
    });

    const baseStop = client!.stopHomeStart;
    client!.stopHomeStart = vi.fn(async (launchId: string) => {
      stopStarted();
      await stopGate;
      return baseStop(launchId);
    });

    const id = launch("Abort during retry backoff");
    void driveLaunch(id);

    await sleepStartedPromise;
    expect(sendCalls).toBe(1);

    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);
    await stopStartedPromise;

    releaseSleep();
    for (let i = 0; i < 20; i++) await Promise.resolve();

    expect(sendCalls).toBe(1);
    expect(homeLaunches.runtime(id)?.blocker).toBeUndefined();

    releaseStop();
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" }));
    expect(sendCalls).toBe(1);
    expect(handoffs).toHaveLength(0);
  });

  it("preserves and hands off a turn legitimately admitted before Stop", async () => {
    let pollHeld!: () => void;
    let releasePoll!: () => void;
    const pollHeldPromise = new Promise<void>((resolve) => { pollHeld = resolve; });
    const pollGate = new Promise<void>((resolve) => { releasePoll = resolve; });

    const baseGet = client!.getHomeStart;
    client!.getHomeStart = vi.fn(async (launchId: string) => {
      if (host.admitted) {
        pollHeld();
        await pollGate;
      }
      return baseGet(launchId);
    });

    const id = launch("Already admitted before stop");
    void driveLaunch(id);

    await pollHeldPromise;
    expect(host.prompts).toHaveLength(1);
    expect(host.admitted).toBe(true);

    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);
    releasePoll();

    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toHaveLength(1);
  });

  it("completes the first send once when held capabilities release without Stop", async () => {
    let capCalls = 0;
    let cap3Held!: () => void;
    let releaseCap3!: () => void;
    const cap3HeldPromise = new Promise<void>((resolve) => { cap3Held = resolve; });
    const cap3Gate = new Promise<void>((resolve) => { releaseCap3 = resolve; });

    const baseCap = client!.getHomeStartCapabilities;
    client!.getHomeStartCapabilities = vi.fn(async () => {
      capCalls++;
      if (capCalls === 3) {
        cap3Held();
        await cap3Gate;
      }
      return baseCap();
    });

    const id = launch("Clean launch without stop");
    void driveLaunch(id);

    await cap3HeldPromise;
    expect(homeLaunches.record(id)?.firstPrompt?.text).toBe("Clean launch without stop");
    expect(host.prompts).toHaveLength(0);

    releaseCap3();
    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toHaveLength(1);
  });

  it("does not clear a replacement blocker or reset hostState when aborted while blocked on a resumable host failure", async () => {
    const id = launch("Resumable host failure then stop");
    host.reserved = true;
    host.phase = "failed";
    host.revision = 2;
    applyHostState(id, {
      ...host.view(id),
      phase: "failed",
      failure: { code: "session_create_failed", resumable: true },
    });

    let stopStarted!: () => void;
    let releaseStop!: () => void;
    const stopStartedPromise = new Promise<void>((resolve) => { stopStarted = resolve; });
    const stopGate = new Promise<void>((resolve) => { releaseStop = resolve; });
    const baseStop = client!.stopHomeStart;
    client!.stopHomeStart = vi.fn(async (launchId: string) => {
      stopStarted();
      await stopGate;
      return baseStop(launchId);
    });

    void driveLaunch(id);
    await vi.waitFor(() =>
      expect(homeLaunches.runtime(id)?.blocker).toEqual({
        code: "host_failed",
        failure: "session_create_failed",
        resumable: true,
      }),
    );

    // Abort the blocked driver and replace it with a stop driver.
    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);
    await stopStartedPromise;
    for (let i = 0; i < 20; i++) await Promise.resolve();

    // Aborted driver must not clear the hostState or clobber the replacement driver.
    expect(homeLaunches.record(id)?.hostState?.phase).toBe("failed");

    releaseStop();
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" }));
    expect(host.prompts).toHaveLength(0);
  });

  it("recovers after a resumable host failure when the active owner is woken", async () => {
    const id = launch("Resumable failure active recovery");
    applyHostState(id, {
      ...host.view(id),
      phase: "failed",
      revision: 2,
      failure: { code: "session_create_failed", resumable: true },
    });

    void driveLaunch(id);
    await vi.waitFor(() =>
      expect(homeLaunches.runtime(id)?.blocker).toEqual({
        code: "host_failed",
        failure: "session_create_failed",
        resumable: true,
      }),
    );

    // Active owner wakes, clears failed hostState, re-reserves, and completes send.
    wakeLaunch(id);
    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toHaveLength(1);
  });

  it("exits cleanly when aborted while polling in follow or during reserveHomeStart", async () => {
    let pollStarted!: () => void;
    let releasePoll!: () => void;
    const pollStartedPromise = new Promise<void>((resolve) => { pollStarted = resolve; });
    const pollGate = new Promise<void>((resolve) => { releasePoll = resolve; });

    const baseGet = client!.getHomeStart;
    client!.getHomeStart = vi.fn(async (launchId: string) => {
      pollStarted();
      await pollGate;
      return baseGet(launchId);
    });

    const id = launch("Abort during follow poll");
    void driveLaunch(id);
    await pollStartedPromise;

    // Halt while follow() getHomeStart is in flight; resolving it must not advance to sendPrompt.
    haltLaunch(id);
    releasePoll();
    for (let i = 0; i < 20; i++) await Promise.resolve();
    expect(host.prompts).toHaveLength(0);
    expect(homeLaunches.record(id)?.hostState?.phase).toBe("reserved");
  });

  it("ignores bindHost rejection and transport exhaustion errors once halted", async () => {
    let capStarted!: () => void;
    let rejectCap!: (err: unknown) => void;
    const capStartedPromise = new Promise<void>((resolve) => { capStarted = resolve; });
    const capGate = new Promise<never>((_resolve, reject) => { rejectCap = reject; });

    client!.getHomeStartCapabilities = vi.fn(async () => {
      capStarted();
      return capGate;
    });

    const id = launch("Abort before capabilities rejection");
    void driveLaunch(id);
    await capStartedPromise;

    haltLaunch(id);
    rejectCap(new LycaonApiError("not found", 404, "not_found"));
    for (let i = 0; i < 20; i++) await Promise.resolve();

    expect(homeLaunches.runtime(id)?.blocker).toBeUndefined();
    expect(host.prompts).toHaveLength(0);
  });

  it("does not write firstPrompt when aborted mid-upload in prepareFirstPrompt", async () => {
    let uploadStarted!: () => void;
    let releaseUpload!: () => void;
    const uploadStartedPromise = new Promise<void>((resolve) => { uploadStarted = resolve; });
    const uploadGate = new Promise<void>((resolve) => { releaseUpload = resolve; });

    const baseUpload = client!.uploadAttachment;
    client!.uploadAttachment = vi.fn(async (...args: Parameters<typeof baseUpload>) => {
      uploadStarted();
      await uploadGate;
      return baseUpload(...args);
    });

    const itemId = "item-abort-upload";
    await stageLaunchBytes(itemId, new Blob(["text"], { type: "text/plain" }));
    const chip: LaunchChip = {
      itemId,
      kind: "bytes",
      name: "note.txt",
      mime: "text/plain",
      byteLength: 4,
      snapshot: "ready",
    };
    const id = launch("Abort mid attachment upload", [chip]);
    void driveLaunch(id);
    await uploadStartedPromise;

    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);

    releaseUpload();
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" }));
    expect(homeLaunches.record(id)?.firstPrompt).toBeUndefined();
    expect(host.prompts).toHaveLength(0);
  });

  it("does not apply replacement prompt state when aborted during replaceFirstPrompt", async () => {
    let reissueStarted!: () => void;
    let releaseReissue!: () => void;
    const reissueStartedPromise = new Promise<void>((resolve) => { reissueStarted = resolve; });
    const reissueGate = new Promise<void>((resolve) => { releaseReissue = resolve; });

    const baseReissue = client!.reissueHomeStartFirstPrompt;
    client!.reissueHomeStartFirstPrompt = vi.fn(async (launchId: string, req) => {
      reissueStarted();
      await reissueGate;
      return baseReissue(launchId, req);
    });

    const id = launch("Original prompt");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 3;
    applyHostState(id, host.view(id));
    updateLaunch(id, (r) => ({
      ...r,
      sendAttempted: true,
      proposedText: "Replacement prompt",
    }));

    void driveLaunch(id);
    await reissueStartedPromise;

    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);

    releaseReissue();
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" }));
    expect(homeLaunches.record(id)?.text).toBe("Original prompt");
    expect(homeLaunches.record(id)?.proposedText).toBe("Replacement prompt");
    expect(host.prompts).toHaveLength(0);
  });

  it("ignores stale transport_failed wakeup after exhausting retries when halted", async () => {
    let attempts = 0;
    client!.sendPrompt = vi.fn(async () => {
      attempts++;
      throw new TypeError("network down");
    });

    const id = launch("Exhaust retries then halt");
    void driveLaunch(id);
    await vi.waitFor(() =>
      expect(homeLaunches.runtime(id)?.blocker).toMatchObject({ code: "transport_failed" }),
    );
    const attemptsBeforeHalt = attempts;

    // Halt while blocked in transport_failed: must not issue another attempt after abort.
    haltLaunch(id);
    for (let i = 0; i < 20; i++) await Promise.resolve();
    expect(attempts).toBe(attemptsBeforeHalt);
  });

  it("revalidates destination on client swap during retry and never leaks payload to a different store", async () => {
    const otherClient = stubClient({
      getHomeStartCapabilities: vi.fn(async () => ({ protocol_version: 1 as const, store_id: "store-2", person_id: "person-2" })),
      reserveHomeStart: vi.fn(),
      getHomeStart: vi.fn(),
      stopHomeStart: vi.fn(),
      sendPrompt: vi.fn(),
      uploadAttachment: vi.fn(),
      reissueHomeStartFirstPrompt: vi.fn(),
    }) as LycaonClient;

    let sendAttempts = 0;
    client!.sendPrompt = vi.fn(async () => {
      sendAttempts++;
      client = otherClient;
      throw new TypeError("connection dropped");
    });

    const id = launch("Keep bound to original store");
    void driveLaunch(id);

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "destination_changed" }));
    expect(sendAttempts).toBe(1);
    expect(otherClient.getHomeStartCapabilities).toHaveBeenCalled();
    expect(otherClient.sendPrompt).not.toHaveBeenCalled();
    expect(otherClient.reserveHomeStart).not.toHaveBeenCalled();
    expect(otherClient.uploadAttachment).not.toHaveBeenCalled();
    expect(otherClient.stopHomeStart).not.toHaveBeenCalled();
    expect(handoffs).toHaveLength(0);
  });

  it("binds attachment upload to the validated client and blocks without mutating a replacement host", async () => {
    let uploadStarted!: () => void;
    let releaseUpload!: () => void;
    const uploadStartedPromise = new Promise<void>((resolve) => { uploadStarted = resolve; });
    const uploadGate = new Promise<void>((resolve) => { releaseUpload = resolve; });

    const otherClient = stubClient({
      getHomeStartCapabilities: vi.fn(async () => ({ protocol_version: 1 as const, store_id: "store-2", person_id: "person-1" })),
      uploadAttachment: vi.fn(),
      sendPrompt: vi.fn(),
      reserveHomeStart: vi.fn(),
    }) as LycaonClient;

    const baseUpload = client!.uploadAttachment;
    client!.uploadAttachment = vi.fn(async (...args: Parameters<typeof baseUpload>) => {
      uploadStarted();
      await uploadGate;
      return baseUpload(...args);
    });

    const itemId = "item-swap-upload";
    await stageLaunchBytes(itemId, new Blob(["hello"], { type: "text/plain" }));
    const chip: LaunchChip = {
      kind: "bytes", itemId, name: "draft.txt", mime: "text/plain", byteLength: 5, snapshot: "ready",
    };
    const id = launch("Upload then swap", [chip]);
    void driveLaunch(id);
    await uploadStartedPromise;

    client = otherClient;
    releaseUpload();

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "destination_changed" }));
    expect(homeLaunches.record(id)?.firstPrompt).toBeUndefined();
    expect(otherClient.uploadAttachment).not.toHaveBeenCalled();
    expect(otherClient.sendPrompt).not.toHaveBeenCalled();
    expect(host.prompts).toHaveLength(0);
  });

  it("discards stale capabilities when the client swaps mid-read", async () => {
    let capStarted!: () => void;
    let releaseCap!: () => void;
    const capStartedPromise = new Promise<void>((resolve) => { capStarted = resolve; });
    const capGate = new Promise<void>((resolve) => { releaseCap = resolve; });

    client!.getHomeStartCapabilities = vi.fn(async () => {
      capStarted();
      await capGate;
      return { protocol_version: 1 as const, store_id: "store-stale", person_id: "person-stale" };
    });

    const replacement = stubClient({
      getHomeStartCapabilities: vi.fn(async () => ({ protocol_version: 1 as const, store_id: "store-2", person_id: "person-2" })),
      reserveHomeStart: vi.fn(),
      sendPrompt: vi.fn(),
    }) as LycaonClient;

    const id = launch("Swap during capabilities");
    updateLaunch(id, (r) => ({ ...r, expectedHost: { storeId: "store-1", personId: "person-1" } }));
    void driveLaunch(id);
    await capStartedPromise;

    client = replacement;
    releaseCap();

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "destination_changed" }));
    expect(homeLaunches.record(id)?.host).toBeUndefined();
    expect(replacement.reserveHomeStart).not.toHaveBeenCalled();
    expect(replacement.sendPrompt).not.toHaveBeenCalled();
  });

  it("binds host before stopHomeStart and refuses to stop a different store", async () => {
    const otherClient = stubClient({
      getHomeStartCapabilities: vi.fn(async () => ({ protocol_version: 1 as const, store_id: "store-2", person_id: "person-2" })),
      stopHomeStart: vi.fn(),
    }) as LycaonClient;

    const id = launch("Bound launch to stop");
    updateLaunch(id, (r) => ({
      ...r,
      host: { storeId: "store-1", personId: "person-1" },
      intent: "stop",
    }));
    client = otherClient;
    void driveLaunch(id);

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "destination_changed" }));
    expect(otherClient.stopHomeStart).not.toHaveBeenCalled();
  });

  it("reconciles prior admission without duplicate send on same-identity reconnect", async () => {
    host.loseNextPromptReply = true;
    const baseSend = client!.sendPrompt;
    const secondClient = host.client();
    client!.sendPrompt = vi.fn(async (sessionId: string, req: PromptRequest) => {
      try {
        return await baseSend(sessionId, req);
      } catch (err) {
        client = secondClient;
        throw err;
      }
    });

    const id = launch("Same-host reconnect after lost reply");
    void driveLaunch(id);

    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toHaveLength(1);
    expect(secondClient.getHomeStartCapabilities).toHaveBeenCalled();
    expect(secondClient.sendPrompt).not.toHaveBeenCalled();
  });

  it.each([
    {
      field: "text",
      mutate: (r: LaunchRecord): LaunchRecord => ({ ...r, text: "Edited draft", firstPrompt: undefined }),
      expectedPrompt: { text: "Edited draft", mode: "agent" },
      expectedLabel: "old.txt",
    },
    {
      field: "mode",
      mutate: (r: LaunchRecord): LaunchRecord => ({ ...r, mode: "ask", firstPrompt: undefined }),
      expectedPrompt: { text: "Original draft", mode: "ask" },
      expectedLabel: "old.txt",
    },
    {
      field: "chips",
      mutate: (r: LaunchRecord, newChip: LaunchChip): LaunchRecord => ({ ...r, chips: [newChip], firstPrompt: undefined }),
      expectedPrompt: { text: "Original draft", mode: "agent" },
      expectedLabel: "new.txt",
    },
  ])("discards stale prepared prompt when $field changes mid-upload while preserving host progress", async ({ mutate, expectedPrompt, expectedLabel }) => {
    let uploadCalls = 0;
    let firstUploadStarted!: () => void;
    let releaseFirstUpload!: () => void;
    const firstUploadStartedPromise = new Promise<void>((resolve) => { firstUploadStarted = resolve; });
    const firstUploadGate = new Promise<void>((resolve) => { releaseFirstUpload = resolve; });

    const baseUpload = client!.uploadAttachment;
    client!.uploadAttachment = vi.fn(async (projectId: string, filename: string, mime: string, body: Blob) => {
      uploadCalls++;
      if (uploadCalls === 1) {
        firstUploadStarted();
        await firstUploadGate;
      }
      return { ...(await baseUpload(projectId, filename, mime, body)), blob_id: `${uploadCalls}`.repeat(64) };
    });

    const oldItem = "item-old-chip";
    const newItem = "item-new-chip";
    await stageLaunchBytes(oldItem, new Blob(["old"], { type: "text/plain" }));
    await stageLaunchBytes(newItem, new Blob(["new"], { type: "text/plain" }));

    const oldChip: LaunchChip = {
      kind: "bytes", itemId: oldItem, name: "old.txt", mime: "text/plain", byteLength: 3, snapshot: "ready",
    };
    const newChip: LaunchChip = {
      kind: "bytes", itemId: newItem, name: "new.txt", mime: "text/plain", byteLength: 3, snapshot: "ready",
    };

    const id = launch("Original draft", [oldChip], "agent");
    void driveLaunch(id);
    await firstUploadStartedPromise;

    host.revision = 9;
    applyHostState(id, host.view(id));
    updateLaunch(id, (r) => mutate(r, newChip));
    releaseFirstUpload();

    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toHaveLength(1);
    expect(host.prompts[0]).toMatchObject({
      ...expectedPrompt,
      attachments: [expect.objectContaining({ blob_id: "2".repeat(64) })],
    });
    expect(homeLaunches.record(id)?.firstPrompt?.attachmentLabels).toEqual([expectedLabel]);
    expect(homeLaunches.record(id)?.hostState?.revision).toBeGreaterThanOrEqual(9);
  });

  it("discards stale upload refusal when the prompt was edited mid-upload", async () => {
    let uploadCalls = 0;
    let firstUploadStarted!: () => void;
    let releaseFirstUpload!: () => void;
    const firstUploadStartedPromise = new Promise<void>((resolve) => { firstUploadStarted = resolve; });
    const firstUploadGate = new Promise<void>((resolve) => { releaseFirstUpload = resolve; });

    const baseUpload = client!.uploadAttachment;
    client!.uploadAttachment = vi.fn(async (...args: Parameters<typeof baseUpload>) => {
      uploadCalls++;
      if (uploadCalls === 1) {
        firstUploadStarted();
        await firstUploadGate;
        throw new LycaonApiError("Attachment too large", 413, "attachment_too_large");
      }
      return baseUpload(...args);
    });

    const badItem = "item-bad-upload";
    await stageLaunchBytes(badItem, new Blob(["big"], { type: "text/plain" }));
    const badChip: LaunchChip = {
      kind: "bytes", itemId: badItem, name: "big.bin", mime: "application/octet-stream", byteLength: 3, snapshot: "ready",
    };

    const id = launch("Draft with oversized file", [badChip]);
    void driveLaunch(id);
    await firstUploadStartedPromise;

    updateLaunch(id, (r) => ({ ...r, text: "Draft without file", chips: [], firstPrompt: undefined }));
    releaseFirstUpload();

    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toEqual([expect.objectContaining({ text: "Draft without file" })]);
    expect(homeLaunches.runtime(id)?.blocker).toBeUndefined();
  });

  it("remains quiescent after a persistent upload refusal and ignores unrelated connection wakes until deliberate retry", async () => {
    let uploadCalls = 0;
    client!.uploadAttachment = vi.fn(async () => {
      uploadCalls++;
      throw new LycaonApiError("Attachment too large", 413, "attachment_too_large");
    });

    const itemId = "item-refused";
    await stageLaunchBytes(itemId, new Blob(["huge"], { type: "text/plain" }));
    const chip: LaunchChip = {
      kind: "bytes", itemId, name: "huge.txt", mime: "text/plain", byteLength: 4, snapshot: "ready",
    };

    const id = launch("Refused attachment", [chip]);
    void driveLaunch(id);

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("send_refused"));
    expect(uploadCalls).toBe(1);
    // The refused file is marked on the launch so remove/replace actions appear in the UI.
    expect(homeLaunches.record(id)?.chips).toEqual([
      expect.objectContaining({ kind: "reject", itemId, name: "huge.txt" }),
    ]);

    // Unrelated connection wakes must not spin-retry a persistent refusal.
    reconnect();
    reconnect();
    for (let i = 0; i < 10; i++) await Promise.resolve();
    expect(uploadCalls).toBe(1);
    expect(homeLaunches.runtime(id)?.blocker?.code).toBe("send_refused");

    // Deliberate user action (removing the refused chip and waking the launch) proceeds cleanly.
    updateLaunch(id, (r) => ({ ...r, chips: [], firstPrompt: undefined }));
    wakeLaunch(id);
    await vi.waitFor(() => expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]));
    expect(host.prompts).toHaveLength(1);
  });

  it("discards stale reissue results when the client swaps mid-request and blocks on a different store", async () => {
    let reissueStarted!: () => void;
    let releaseReissue!: () => void;
    const reissueStartedPromise = new Promise<void>((resolve) => { reissueStarted = resolve; });
    const reissueGate = new Promise<void>((resolve) => { releaseReissue = resolve; });

    const baseReissue = client!.reissueHomeStartFirstPrompt;
    client!.reissueHomeStartFirstPrompt = vi.fn(async (launchId: string, req) => {
      reissueStarted();
      await reissueGate;
      return baseReissue(launchId, req);
    });

    const otherClient = stubClient({
      getHomeStartCapabilities: vi.fn(async () => ({ protocol_version: 1 as const, store_id: "store-2", person_id: "person-2" })),
      reissueHomeStartFirstPrompt: vi.fn(),
      sendPrompt: vi.fn(),
    }) as LycaonClient;

    const id = launch("Initial text");
    host.reserved = true;
    host.phase = "session_bound";
    host.operation = id;
    host.revision = 2;
    applyHostState(id, host.view(id));
    updateLaunch(id, (r) => ({
      ...r,
      host: { storeId: "store-1", personId: "person-1" },
      sendAttempted: true,
      proposedText: "Edited text",
    }));

    void driveLaunch(id);
    await reissueStartedPromise;

    client = otherClient;
    releaseReissue();

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "destination_changed" }));
    expect(homeLaunches.record(id)?.text).toBe("Initial text");
    expect(homeLaunches.record(id)?.proposedText).toBe("Edited text");
    expect(otherClient.reissueHomeStartFirstPrompt).not.toHaveBeenCalled();
    expect(otherClient.sendPrompt).not.toHaveBeenCalled();
  });

  it("does not retry sendPrompt or clear a successor blocker when halted on the same client during retry sleep", async () => {
    let sleepStarted!: () => void;
    const sleepStartedPromise = new Promise<void>((resolve) => { sleepStarted = resolve; });
    configureLaunchDriver({
      client: () => client,
      onConnectionChange: (listener) => { reconnect = listener; return () => undefined; },
      handoff: (launchId, chat, followUp) => handoffs.push({ launchId, sessionId: chat.sessionId, ...(followUp ? { followUp } : {}) }),
      sleep: (_ms, signal) => {
        sleepStarted();
        return new Promise<void>((resolve) => {
          if (signal.aborted) { resolve(); return; }
          signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    let sendCalls = 0;
    client!.sendPrompt = vi.fn(async () => {
      sendCalls++;
      if (sendCalls === 1) throw new TypeError("transient socket drop");
      return { status: "queued" as const, operation_id: "op", message_id: "msg", session_revision: 1 };
    });

    const id = launch("Old prompt before discard");
    void driveLaunch(id);
    await sleepStartedPromise;
    expect(sendCalls).toBe(1);

    // Halt on the same client (as in discard/startAgain) while retry sleep is active.
    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" }));
    for (let i = 0; i < 20; i++) await Promise.resolve();
    expect(sendCalls).toBe(1);
    expect(host.prompts).toHaveLength(0);
    expect(handoffs).toHaveLength(0);
    expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" });
  });

  it("does not resend the old prompt or clear a successor blocker when halted while blocked on transport_failed", async () => {
    let sendCalls = 0;
    const baseSend = client!.sendPrompt;
    client!.sendPrompt = vi.fn(async (sessionId: string, req: PromptRequest) => {
      sendCalls++;
      if (sendCalls <= 4) throw new TypeError("offline gateway");
      return baseSend(sessionId, req);
    });

    const id = launch("Prompt exhausted retries");
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("transport_failed"));
    expect(sendCalls).toBe(4);

    // Halt while blocked in transport_failed and install a successor stop driver on the same client.
    updateLaunch(id, (r) => ({ ...r, intent: "stop" }));
    haltLaunch(id);
    void driveLaunch(id);

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" }));
    for (let i = 0; i < 20; i++) await Promise.resolve();
    expect(sendCalls).toBe(4);
    expect(host.prompts).toHaveLength(0);
    expect(handoffs).toHaveLength(0);
    expect(homeLaunches.runtime(id)?.blocker).toEqual({ code: "stopped" });
  });

  it("uses the default retry backoff timer and aborts it cleanly on halt", async () => {
    vi.useFakeTimers();
    try {
      configureLaunchDriver({
        client: () => client,
        onConnectionChange: (listener) => { reconnect = listener; return () => undefined; },
        handoff: (launchId, chat, followUp) => handoffs.push({ launchId, sessionId: chat.sessionId, ...(followUp ? { followUp } : {}) }),
      });

      let sendCalls = 0;
      const baseSend = client!.sendPrompt;
      client!.sendPrompt = vi.fn(async (sessionId: string, req: PromptRequest) => {
        sendCalls++;
        if (sendCalls === 1) throw new TypeError("transient drop");
        return baseSend(sessionId, req);
      });

      const id = launch("Retry via default sleep");
      void driveLaunch(id);
      await vi.advanceTimersByTimeAsync(300);
      expect(sendCalls).toBe(1);
      await vi.advanceTimersByTimeAsync(1_000);
      expect(handoffs).toEqual([{ launchId: id, sessionId: SESSION }]);
      expect(sendCalls).toBe(2);

      // Now verify defaultSleep aborts cleanly when halted before the timer fires.
      let secondSendCalls = 0;
      client!.sendPrompt = vi.fn(async () => {
        secondSendCalls++;
        throw new TypeError("transient drop");
      });
      const id2 = launch("Halted during default sleep");
      void driveLaunch(id2);
      await vi.advanceTimersByTimeAsync(300);
      expect(secondSendCalls).toBe(1);
      haltLaunch(id2);
      await vi.advanceTimersByTimeAsync(5_000);
      expect(secondSendCalls).toBe(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("discards in-flight upload preparation when the client swaps mid-upload", async () => {
    let uploadStarted!: () => void;
    let releaseUpload!: () => void;
    const uploadStartedPromise = new Promise<void>((resolve) => { uploadStarted = resolve; });
    const uploadGate = new Promise<void>((resolve) => { releaseUpload = resolve; });

    const baseUpload = client!.uploadAttachment;
    client!.uploadAttachment = vi.fn(async (...args: Parameters<LycaonClient["uploadAttachment"]>) => {
      uploadStarted();
      await uploadGate;
      return baseUpload(...args);
    });

    const otherClient = stubClient({
      getHomeStartCapabilities: vi.fn(async () => ({ protocol_version: 1 as const, store_id: "store-2", person_id: "person-2" })),
      uploadAttachment: vi.fn(),
      sendPrompt: vi.fn(),
    });

    const itemId = "item-swap-mid-upload";
    await stageLaunchBytes(itemId, new Blob(["payload"], { type: "text/plain" }));
    const chip: LaunchChip = {
      kind: "bytes", itemId, name: "payload.txt", mime: "text/plain", byteLength: 7, snapshot: "ready",
    };

    const id = launch("Prompt with upload swap", [chip]);
    void driveLaunch(id);
    await uploadStartedPromise;

    client = otherClient;
    releaseUpload();

    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker?.code).toBe("destination_changed"));
    expect(otherClient.uploadAttachment).not.toHaveBeenCalled();
    expect(otherClient.sendPrompt).not.toHaveBeenCalled();
    expect(host.prompts).toHaveLength(0);
  });

  it("discards in-flight upload preparation when the launch is halted mid-upload", async () => {
    let uploadStarted!: () => void;
    let releaseUpload!: () => void;
    const uploadStartedPromise = new Promise<void>((resolve) => { uploadStarted = resolve; });
    const uploadGate = new Promise<void>((resolve) => { releaseUpload = resolve; });

    const baseUpload = client!.uploadAttachment;
    client!.uploadAttachment = vi.fn(async (...args: Parameters<LycaonClient["uploadAttachment"]>) => {
      uploadStarted();
      await uploadGate;
      return baseUpload(...args);
    });

    const itemId = "item-halt-mid-upload";
    await stageLaunchBytes(itemId, new Blob(["payload"], { type: "text/plain" }));
    const chip: LaunchChip = {
      kind: "bytes", itemId, name: "payload.txt", mime: "text/plain", byteLength: 7, snapshot: "ready",
    };

    const haltedId = launch("Prompt halted mid-upload", [chip]);
    const haltedSettled = driveLaunch(haltedId);
    await uploadStartedPromise;
    haltLaunch(haltedId);
    releaseUpload();
    await haltedSettled;
    expect(host.prompts).toHaveLength(0);
    expect(handoffs).toHaveLength(0);
  });

  it("delivers and hands off the unhalted same-client mid-upload control on driver settlement", async () => {
    let uploadStarted!: () => void;
    let releaseUpload!: () => void;
    const uploadStartedPromise = new Promise<void>((resolve) => { uploadStarted = resolve; });
    const uploadGate = new Promise<void>((resolve) => { releaseUpload = resolve; });

    const baseUpload = client!.uploadAttachment;
    client!.uploadAttachment = vi.fn(async (...args: Parameters<LycaonClient["uploadAttachment"]>) => {
      uploadStarted();
      await uploadGate;
      return baseUpload(...args);
    });

    const itemId = "item-control-mid-upload";
    await stageLaunchBytes(itemId, new Blob(["payload"], { type: "text/plain" }));
    const chip: LaunchChip = {
      kind: "bytes", itemId, name: "payload.txt", mime: "text/plain", byteLength: 7, snapshot: "ready",
    };

    const controlId = launch("Prompt completed mid-upload control", [chip]);
    const controlSettled = driveLaunch(controlId);
    await uploadStartedPromise;
    releaseUpload();
    await controlSettled;
    expect(host.prompts).toHaveLength(1);
    expect(host.prompts[0]?.text).toBe("Prompt completed mid-upload control");
    expect(handoffs).toEqual([{ launchId: controlId, sessionId: SESSION }]);
  });

  it("handles failed background manifest writes without unhandled rejections and recovers on the next write", async () => {
    const outbox = memoryHomeOutbox();
    const baseCommit = outbox.commit.bind(outbox);
    let failWrites = false;
    outbox.commit = async (...args) => {
      if (failWrites) throw new Error("disk full");
      return baseCommit(...args);
    };
    resetHomeLaunchesForTest(outbox);

    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const unhandled: unknown[] = [];
    const onUnhandled = (reason: unknown) => { unhandled.push(reason); };
    process.on("unhandledRejection", onUnhandled);
    const flushRejected = async () => {
      await flushHomeLaunchWrites();
      await new Promise((resolve) => setTimeout(resolve, 0));
    };

    try {
      const id = launch("Initial");
      await flushRejected();
      expect(homeLaunches.runtime(id)).toMatchObject({ save: "saved" });

      failWrites = true;
      updateLaunch(id, (record) => ({ ...record, text: "Edited while failing" }));
      await flushRejected();
      expect(unhandled).toEqual([]);
      expect(homeLaunches.runtime(id)).toMatchObject({ save: "failed", saveError: "disk full" });

      applyHostState(id, { ...host.view(id), phase: "session_bound", revision: 2 });
      await flushRejected();
      expect(unhandled).toEqual([]);
      expect(homeLaunches.runtime(id)).toMatchObject({ save: "failed", saveError: "disk full" });

      rememberHost({ storeId: "store-a", personId: "person-a" });
      await flushRejected();
      expect(unhandled).toEqual([]);
      expect(notices.index().get(noticeScopeKey(APP_SCOPE)) ?? []).toMatchObject([
        { code: "home_state_save_failed", message: "disk full" },
      ]);

      setForegroundLaunch(undefined);
      await flushRejected();
      expect(unhandled).toEqual([]);
      expect(notices.index().get(noticeScopeKey(APP_SCOPE)) ?? []).toMatchObject([
        { code: "home_state_save_failed", message: "disk full" },
      ]);

      failWrites = false;
      updateLaunch(id, (record) => ({ ...record, text: "Saved after recovery" }));
      await flushRejected();
      expect(homeLaunches.runtime(id)).toMatchObject({ save: "saved", saveError: undefined });
      expect(outbox.manifest().launches.find((record) => record.launchId === id)?.text).toBe("Saved after recovery");

      setForegroundLaunch(id);
      await flushRejected();
      expect(unhandled).toEqual([]);
      // Saving foregroundLaunchId does not clear the notice while knownHost still needs to be saved.
      expect(notices.index().get(noticeScopeKey(APP_SCOPE)) ?? []).toHaveLength(1);
      expect(outbox.manifest().foregroundLaunchId).toBe(id);

      rememberHost({ storeId: "store-a", personId: "person-a" });
      await flushRejected();
      expect(unhandled).toEqual([]);
      expect(notices.index().get(noticeScopeKey(APP_SCOPE)) ?? []).toHaveLength(0);
      expect(outbox.manifest().knownHost).toEqual({ storeId: "store-a", personId: "person-a" });
    } finally {
      process.off("unhandledRejection", onUnhandled);
      registerNoticePublisher(null);
    }
  });

  it("retries once with the same operation_id when the first prompt receipt is lost via BackendTransportError", async () => {
    const seenOperationIds: string[] = [];
    let loseFirst = true;
    const baseSend = client!.sendPrompt;
    client!.sendPrompt = vi.fn(async (sessionId: string, req: PromptRequest) => {
      seenOperationIds.push(req.operation_id);
      const receipt = await baseSend(sessionId, req);
      if (loseFirst) {
        loseFirst = false;
        throw new BackendTransportError(new TypeError("Load failed"), "reachable");
      }
      return receipt;
    });

    const id = launch("First prompt lost answer");
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));

    expect(host.prompts).toHaveLength(1);
    expect(seenOperationIds).toEqual([id, id]);
  });

  it("retries once with the same operation_id when the first prompt receipt carries another operation_id", async () => {
    const seenOperationIds: string[] = [];
    let mismatchFirst = true;
    const baseSend = client!.sendPrompt;
    client!.sendPrompt = vi.fn(async (sessionId: string, req: PromptRequest) => {
      seenOperationIds.push(req.operation_id);
      const receipt = await baseSend(sessionId, req);
      if (mismatchFirst) {
        mismatchFirst = false;
        return { ...receipt, operation_id: "00000000-0000-4000-8000-000000000099" };
      }
      return receipt;
    });

    const id = launch("First prompt mismatched once");
    void driveLaunch(id);
    await vi.waitFor(() => expect(handoffs).toHaveLength(1));

    expect(host.prompts).toHaveLength(1);
    expect(seenOperationIds).toEqual([id, id]);
  });

  it("blocks instead of handing off when the first prompt receipt persistently carries a wrong operation_id", async () => {
    const seenOperationIds: string[] = [];
    const baseSend = client!.sendPrompt;
    client!.sendPrompt = vi.fn(async (sessionId: string, req: PromptRequest) => {
      seenOperationIds.push(req.operation_id);
      const receipt = await baseSend(sessionId, req);
      return { ...receipt, operation_id: "00000000-0000-4000-8000-000000000099" };
    });

    const id = launch("First prompt always mismatched");
    await driveLaunch(id);

    expect(seenOperationIds).toEqual([id, id]);
    expect(handoffs).toHaveLength(0);
    expect(homeLaunches.runtime(id)?.blocker).toMatchObject({
      code: "unknown",
      message: expect.stringMatching(/operation_id/i),
    });
  });

  it("treats a 4xx host refusal on the first prompt as an immediate refusal without retrying", async () => {
    const seenOperationIds: string[] = [];
    client!.sendPrompt = vi.fn(async (_sessionId: string, req: PromptRequest) => {
      seenOperationIds.push(req.operation_id);
      throw new LycaonApiError("Invalid prompt", 400, "invalid_request");
    });

    const id = launch("First prompt refused");
    void driveLaunch(id);
    await vi.waitFor(() => expect(homeLaunches.runtime(id)?.blocker).toMatchObject({
      code: "send_refused",
      message: "Invalid prompt",
    }));

    expect(seenOperationIds).toEqual([id]);
    expect(handoffs).toHaveLength(0);
  });
});
