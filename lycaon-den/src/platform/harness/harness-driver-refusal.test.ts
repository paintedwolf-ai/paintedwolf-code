// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { installHarnessDriver } from "./harness-driver.ts";
import { sendChatPrompt } from "../../chat/session/session-lifecycle.ts";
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

function makeClient(overrides: ClientStubs = {}) {
  return stubClient({
    listSessionMessages: vi.fn().mockResolvedValue({
      messages: [],
      watermark: 0,
      turn_clocks: {},
      turn_loads: {},
    }),
    sendPrompt: vi.fn().mockRejectedValue(new TypeError("Failed to fetch")),
    getSession: vi.fn().mockResolvedValue(idleSession),
    getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
    listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
    listWorkflows: vi.fn().mockResolvedValue([]),
    listBlueprints: vi.fn().mockResolvedValue([]),
    ...overrides,
  });
}

describe("harness sendPrompt refusal and uncertain submission", () => {
  let appStore: ReturnType<typeof createAppStore>;
  let client: ReturnType<typeof makeClient>;

  beforeEach(() => {
    vi.useFakeTimers();
    appStore = createAppStore();
    appStore.actions.setCurrentSession(idleSession);
    resetSessionSnapshotReads(appStore);
    bindAppConnection(connectionServicesFixture({ app: appStore }));
    client = makeClient();
    setLycaonClientForTest(client);
    document.body.innerHTML =
      '<div data-testid="chat-stream" data-session-id="session-1"></div>' +
      '<textarea data-testid="chat-composer"></textarea>' +
      '<button data-testid="composer-send">Send</button>';
    for (const element of document.body.children) {
      Object.defineProperty(element, "offsetParent", {
        configurable: true,
        get: () => document.body,
      });
    }
    installHarnessDriver();
  });

  afterEach(() => {
    delete window.__harness;
    setLycaonClientForTest(null);
    document.body.replaceChildren();
    vi.useRealTimers();
  });

  it.each(["ask-answer", "approval-reject"] as const)(
    "preserves the existing composer draft when refused for %s before editing",
    async (action) => {
      const composer = document.querySelector<HTMLTextAreaElement>('[data-testid="chat-composer"]')!;
      const send = document.querySelector<HTMLButtonElement>('[data-testid="composer-send"]')!;
      composer.value = "keep my draft";
      send.setAttribute("data-composer-action", action);

      const res = await window.__harness!.sendPrompt("replacement text");
      expect(res).toMatchObject({
        ok: false,
        phase: "preflight",
        submitted: false,
        composerAction: action,
      });
      expect(composer.value).toBe("keep my draft");
      expect(client.sendPrompt).not.toHaveBeenCalled();
    },
  );

  it("reports submission uncertainty when sendPrompt loses connection after click", async () => {
    const composer = document.querySelector<HTMLTextAreaElement>('[data-testid="chat-composer"]')!;
    const send = document.querySelector<HTMLButtonElement>('[data-testid="composer-send"]')!;
    send.addEventListener("click", () => {
      void sendChatPrompt(
        appStore,
        stalledRecents(),
        async () => client,
        "session-1",
        "proj-1",
        "/tmp/p",
        emptyProjects,
        composer.value,
      ).catch(() => undefined);
    });

    const pending = window.__harness!.sendPrompt("hello");
    await vi.advanceTimersByTimeAsync(1_000);
    const res = await pending;
    const sentOpId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id;
    expect(res).toMatchObject({
      ok: false,
      phase: "submission",
      submitted: true,
      uncertain: true,
      operationId: sentOpId,
    });
  });
});
