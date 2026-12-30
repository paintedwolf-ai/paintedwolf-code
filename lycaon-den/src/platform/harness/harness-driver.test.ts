// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { installHarnessDriver } from "./harness-driver.ts";
import {
  capturePromptSubmissions,
  sendChatPrompt,
} from "../../chat/session/session-lifecycle.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient, type ClientStubs } from "../../test/client-fixture.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";
import { stalledRecents } from "../../chat/session/session-lifecycle-test-fixture.ts";
import { resetSessionSnapshotReads } from "../../api/session-snapshot-refresh.ts";
import {
  bindAppConnection,
  setLycaonClientForTest,
} from "../connection/app-connection.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";

const idleSession = {
  mode: "agent" as const,
  started: true,
  root_session_id: "session-1",
  id: "session-1",
  owner_person_id: "00000000-0000-4000-8000-000000000002",
  project_id: "proj-1",
  workspace_path: "/tmp/p",
  posture: "build" as const,
  status: "idle" as const,
  created_at: "t",
  activity_at: "t",
  updated_at: "t",
};

function messagePage(
  messages: Array<{ id: string; role: "user"; content: string; seq: number }>,
  watermark: number,
) {
  return {
    messages: messages as never[],
    watermark,
    turn_clocks: {},
    turn_loads: {},
  };
}

function makeClient(overrides: ClientStubs = {}) {
  return stubClient({
    listSessionMessages: vi.fn().mockResolvedValue(messagePage([], 0)),
    sendPrompt: vi.fn(async (_sessionId: string, req: { operation_id: string }) => ({
      status: "queued" as const,
      operation_id: req.operation_id,
      message_id: "message-1",
      session_revision: 7,
    })),
    getSession: vi.fn().mockResolvedValue(idleSession),
    getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
    listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
    listWorkflows: vi.fn().mockResolvedValue([]),
    listBlueprints: vi.fn().mockResolvedValue([]),
    ...overrides,
  });
}

describe("harness prompt admission", () => {
  let appStore: ReturnType<typeof createAppStore>;
  let client: ReturnType<typeof makeClient>;

  beforeEach(() => {
    vi.useFakeTimers();
    appStore = createAppStore();
    appStore.actions.setCurrentSession(idleSession);
    resetSessionSnapshotReads(appStore);
    bindAppConnection(connectionServicesFixture());
    client = makeClient();
    setLycaonClientForTest(client);
    document.body.innerHTML =
      '<div data-testid="chat-stream" data-session-id="session-1"></div>' +
      '<textarea data-testid="chat-composer"></textarea>' +
      '<button data-testid="composer-send" disabled>Send</button>';
    for (const element of document.body.children) {
      Object.defineProperty(element, "offsetParent", { configurable: true, get: () => document.body });
    }
    installHarnessDriver();
  });

  afterEach(() => {
    delete window.__harness;
    setLycaonClientForTest(null);
    document.body.replaceChildren();
    vi.useRealTimers();
  });

  function wireSendButton(button: HTMLButtonElement, onClick?: () => void) {
    button.addEventListener("click", () => {
      onClick?.();
      const input = document.querySelector("textarea")!;
      const sessionId =
        document.querySelector('[data-testid="chat-stream"]')?.getAttribute("data-session-id") ??
        "session-1";
      void sendChatPrompt(
        appStore,
        stalledRecents(),
        async () => client,
        sessionId,
        "proj-1",
        "/tmp/p",
        emptyProjects,
        input.value,
      ).catch(() => undefined);
    });
  }

  it("reports blocked submission instead of claiming an idle chat completed a prompt", async () => {
    const submit = vi.fn();
    document.querySelector("textarea")!.addEventListener("keydown", submit);
    document.querySelector("button")!.addEventListener("click", submit);
    const result = window.__harness!.prompt("hello");
    await vi.advanceTimersByTimeAsync(6_000);
    expect(await result).toMatchObject({ ok: false });
    expect(submit).not.toHaveBeenCalled();
  });

  it("submits once the actual send control accepts input and correlates by accepted message_id", async () => {
    const button = document.querySelector("button")!;
    const submit = vi.fn();
    wireSendButton(button, submit);
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 0))
      .mockResolvedValue(
        messagePage(
          [
            { id: "competitor-msg", role: "user", content: "hello", seq: 1 },
            { id: "message-1", role: "user", content: "hello", seq: 2 },
          ],
          2,
        ),
      );

    const result = window.__harness!.sendPrompt("hello");
    button.disabled = false;
    await vi.advanceTimersByTimeAsync(500);
    const sentOpId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id;
    expect(typeof sentOpId).toBe("string");
    expect(await result).toMatchObject({
      ok: true,
      sent: "hello",
      messageId: "message-1",
      operationId: sentOpId,
    });
    expect(submit).toHaveBeenCalledOnce();
  });

  it("normalizes CRLF prompt text to match the accepted transcript form", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    wireSendButton(button);
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 0))
      .mockResolvedValue(
        messagePage(
          [{ id: "message-1", role: "user", content: "line1\nline2", seq: 1 }],
          1,
        ),
      );

    const pending = window.__harness!.sendPrompt("line1\r\nline2");
    await vi.advanceTimersByTimeAsync(500);
    const sentOpId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id;
    expect(await pending).toMatchObject({
      ok: true,
      sent: "line1\nline2",
      messageId: "message-1",
      operationId: sentOpId,
    });
    expect(client.sendPrompt).toHaveBeenCalledWith(
      "session-1",
      expect.objectContaining({ text: "line1\nline2" }),
    );
  });

  it("rejects when an identical-text competitor arrives while the intended submission is refused", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    wireSendButton(button);
    vi.mocked(client.sendPrompt).mockRejectedValueOnce(new Error("prompt refused"));
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 5))
      .mockResolvedValue(
        messagePage([{ id: "competitor-msg", role: "user", content: "hello", seq: 6 }], 6),
      );

    const result = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(500);
    expect(await result).toMatchObject({ ok: false });
  });

  it("does not report completion when an enabled composer rejects its draft synchronously", async () => {
    document.querySelector("button")!.disabled = false;
    const result = window.__harness!.prompt("rejected inline draft");
    await vi.advanceTimersByTimeAsync(500);
    expect(await result).toMatchObject({ ok: false });
  });

  it("aborts before clicking when session switches while baseline read is pending", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    const clicks: string[] = [];
    button.addEventListener("click", () => {
      clicks.push(
        document.querySelector('[data-testid="chat-stream"]')?.getAttribute("data-session-id") ?? "",
      );
    });

    let resolveBaseline: (v: ReturnType<typeof messagePage>) => void = () => {};
    vi.mocked(client.listSessionMessages).mockImplementationOnce(
      () => new Promise((resolve) => { resolveBaseline = resolve; }),
    );

    const pending = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(100);
    document.querySelector('[data-testid="chat-stream"]')!.setAttribute("data-session-id", "session-2");
    resolveBaseline(messagePage([], 0));
    expect(await pending).toMatchObject({ ok: false });
    expect(clicks).toEqual([]);
  });

  it("rejects when a deferred admission page returns the accepted ID after session switches", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    wireSendButton(button);

    let resolveAdmission: (v: ReturnType<typeof messagePage>) => void = () => {};
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 0))
      .mockImplementationOnce(() => new Promise((resolve) => { resolveAdmission = resolve; }));

    const pending = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(100);
    // Switch session while admission read is in flight, then resolve with the accepted ID.
    document.querySelector('[data-testid="chat-stream"]')!.setAttribute("data-session-id", "session-2");
    resolveAdmission(messagePage([{ id: "message-1", role: "user", content: "hello", seq: 1 }], 1));
    await vi.advanceTimersByTimeAsync(100);
    const sentOpId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id;
    expect(await pending).toMatchObject({
      ok: false,
      phase: "admission",
      submitted: true,
      uncertain: true,
      operationId: sentOpId,
      messageId: "message-1",
    });
  });

  it("aborts before clicking when the client changes on the same session during baseline read", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    const clicks: number[] = [];
    button.addEventListener("click", () => { clicks.push(1); });

    let resolveBaseline: (v: ReturnType<typeof messagePage>) => void = () => {};
    vi.mocked(client.listSessionMessages).mockImplementationOnce(
      () => new Promise((resolve) => { resolveBaseline = resolve; }),
    );

    const pending = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(100);
    // Same session, but connection client is replaced.
    setLycaonClientForTest(makeClient());
    resolveBaseline(messagePage([], 0));
    await vi.advanceTimersByTimeAsync(100);
    expect(await pending).toMatchObject({ ok: false });
    expect(clicks).toEqual([]);
  });

  it("rejects when the client changes on the same session during admission observation", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    wireSendButton(button);

    let resolveAdmission: (v: ReturnType<typeof messagePage>) => void = () => {};
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 0))
      .mockImplementationOnce(() => new Promise((resolve) => { resolveAdmission = resolve; }));

    const pending = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(100);
    setLycaonClientForTest(makeClient());
    resolveAdmission(messagePage([{ id: "message-1", role: "user", content: "hello", seq: 1 }], 1));
    await vi.advanceTimersByTimeAsync(100);
    const sentOpId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id;
    expect(await pending).toMatchObject({
      ok: false,
      phase: "admission",
      submitted: true,
      uncertain: true,
      operationId: sentOpId,
      messageId: "message-1",
    });
  });

  it("fails boundedly when baseline or admission transcript reads stall without repeating clicks", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    const clicks: number[] = [];
    button.addEventListener("click", () => { clicks.push(1); });

    // Stalled baseline read.
    vi.mocked(client.listSessionMessages).mockImplementationOnce(() => new Promise(() => {}));
    const stalledBaseline = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(5_500);
    expect(await stalledBaseline).toMatchObject({ ok: false });
    expect(clicks).toEqual([]);

    // Stalled admission read after one click.
    wireSendButton(button);
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 0))
      .mockImplementationOnce(() => new Promise(() => {}));
    const stalledAdmission = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(5_500);
    expect(await stalledAdmission).toMatchObject({ ok: false });
    expect(clicks).toEqual([1]);
  });

  it("returns structured failure when baseline transcript read rejects before clicking", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    const clicks = vi.fn();
    wireSendButton(button, clicks);
    vi.mocked(client.listSessionMessages).mockRejectedValueOnce(new Error("transcript read failed"));

    const result = await window.__harness!.sendPrompt("hello");
    expect(result).toMatchObject({
      ok: false,
      phase: "baseline",
      submitted: false,
    });
    expect(result).not.toHaveProperty("uncertain", true);
    expect(clicks).not.toHaveBeenCalled();
    expect(client.sendPrompt).not.toHaveBeenCalled();
  });

  it("returns structured uncertain admission when post-click transcript read rejects without retrying the click", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    const clicks = vi.fn();
    wireSendButton(button, clicks);
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 0))
      .mockRejectedValueOnce(new Error("admission transcript read failed"));

    const pending = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(200);
    const result = await pending;
    const sentOpId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id;
    expect(result).toMatchObject({
      ok: false,
      phase: "admission",
      submitted: true,
      uncertain: true,
      operationId: sentOpId,
      messageId: "message-1",
    });
    expect(clicks).toHaveBeenCalledOnce();
    expect(client.sendPrompt).toHaveBeenCalledOnce();
  });

  it("carries the active session_id on llm.pending and llm.respond and refuses mismatched sessions", async () => {
    const fetchSpy = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/harness/llm/pending")) {
        return new Response(
          JSON.stringify({ pending: true, id: "req-1", session_id: "session-1" }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({ ok: true }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });
    vi.stubGlobal("fetch", fetchSpy);
    try {
      const pending = await window.__harness!.llm.pending(2_500);
      expect(pending).toMatchObject({ pending: true, id: "req-1", session_id: "session-1" });
      expect(String(fetchSpy.mock.calls[0]?.[0])).toContain(
        "/harness/llm/pending?wait=2500&session_id=session-1",
      );

      const replied = await window.__harness!.llm.respond({ text: "ok" });
      expect(replied).toMatchObject({ ok: true });
      expect(String(fetchSpy.mock.calls[1]?.[0])).toContain(
        "/harness/llm/pending?wait=0&session_id=session-1",
      );
      expect(String(fetchSpy.mock.calls[2]?.[0])).toContain("/harness/llm/respond");

      // Mismatched session_id from backend must not be answered.
      fetchSpy.mockImplementationOnce(async () =>
        new Response(
          JSON.stringify({ pending: true, id: "req-other", session_id: "session-other" }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
      const refused = await window.__harness!.llm.respond({ text: "wrong session" });
      expect(refused).toMatchObject({ ok: false });
      expect(fetchSpy).toHaveBeenCalledTimes(4);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("paginates past 100 competing messages to find the accepted message_id", async () => {
    const button = document.querySelector("button")!;
    button.disabled = false;
    wireSendButton(button);

    const competing = Array.from({ length: 100 }, (_, i) => ({
      id: `comp-${i + 1}`,
      role: "user" as const,
      content: "hello",
      seq: i + 1,
    }));
    vi.mocked(client.listSessionMessages)
      .mockResolvedValueOnce(messagePage([], 0))
      .mockResolvedValueOnce(messagePage(competing, 100))
      .mockResolvedValueOnce(
        messagePage([{ id: "message-1", role: "user", content: "hello", seq: 101 }], 101),
      );

    const pending = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(500);
    expect(await pending).toMatchObject({ ok: true, sent: "hello", messageId: "message-1" });
    expect(client.listSessionMessages).toHaveBeenCalledWith("session-1", {
      limit: 100,
      afterMessageId: "comp-100",
    });
  });

  it("leaves normal dispatch untouched outside capture and restores outer scope on nested capture", async () => {
    const { submissions: outer } = capturePromptSubmissions(() => {
      const { submissions: inner } = capturePromptSubmissions(() => {
        void sendChatPrompt(
          appStore,
          stalledRecents(),
          async () => client,
          "session-1",
          "proj-1",
          "/tmp/p",
          emptyProjects,
          "nested",
        );
      });
      expect(inner).toHaveLength(1);
    });
    expect(outer).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(100);
    expect(await outer[0]!.outcome).toMatchObject({ kind: "accepted", messageId: "message-1" });

    // After the capture frame exits, a normal sendChatPrompt runs identically and is not captured.
    const normalPromise = sendChatPrompt(
      appStore,
      stalledRecents(),
      async () => client,
      "session-1",
      "proj-1",
      "/tmp/p",
      emptyProjects,
      "normal",
    );
    await vi.advanceTimersByTimeAsync(100);
    await expect(normalPromise).resolves.toBeUndefined();
    expect(outer).toHaveLength(1);
    expect(client.sendPrompt).toHaveBeenCalledTimes(2);
  });

  it("opens a new chat from a full stage without waiting for an absent conversation", async () => {
    document.body.innerHTML = '<button data-testid="new-chat-btn">New chat</button>';
    const button = document.querySelector("button")!;
    Object.defineProperty(button, "offsetParent", { get: () => document.body });
    button.addEventListener("click", () => {
      document.body.insertAdjacentHTML(
        "beforeend",
        '<div class="den-resident-surface"><div class="den-shell-stage--chat"><div data-testid="chat-stream" data-session-id="new-session"></div><textarea data-testid="chat-composer"></textarea></div></div>',
      );
    });
    const result = window.__harness!.newSession();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await result).toMatchObject({ ok: true, state: { sessionId: "new-session" } });
  });

  it("stands in for the shell's web engine fact", () => {
    expect(window.__harness!.setWebEngine("webkitgtk", "2.54.1")).toEqual({ ok: true, webkitAtspiWorkaround: true });
    expect(document.documentElement.hasAttribute("data-den-webkit-atspi-workaround")).toBe(true);
    expect(window.__harness!.setWebEngine("wkwebview")).toEqual({ ok: true, webkitAtspiWorkaround: false });
    expect(document.documentElement.hasAttribute("data-den-webkit-atspi-workaround")).toBe(false);
  });
});
