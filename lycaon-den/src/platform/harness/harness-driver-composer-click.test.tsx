// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render } from "@solidjs/testing-library";
import { Composer } from "../../test/composer-view-fixture.tsx";
import { createShellChatActions } from "../../components/shell/shell-chat-actions.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";
import { stalledRecents } from "../../chat/session/session-lifecycle-test-fixture.ts";
import { resetSessionSnapshotReads } from "../../api/session-snapshot-refresh.ts";
import {
  bindAppConnection,
  setLycaonClientForTest,
} from "../connection/app-connection.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { installHarnessDriver } from "./harness-driver.ts";

describe("harness sendPrompt mounted Composer click correlation", () => {
  afterEach(() => {
    delete window.__harness;
    setLycaonClientForTest(null);
    cleanup();
    document.body.replaceChildren();
  });

  it("captures sendChatPrompt synchronously through a mounted Composer click without an async gap", async () => {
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
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(idle);
    resetSessionSnapshotReads(appStore);
    bindAppConnection(connectionServicesFixture({ app: appStore }));
    const client = stubClient({
      listSessionMessages: vi
        .fn()
        .mockResolvedValueOnce({ messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} })
        .mockResolvedValue({
          messages: [
            { id: "other-msg", role: "user", content: "real click prompt", seq: 1 } as never,
            { id: "real-click-msg", role: "user", content: "real click prompt", seq: 2 } as never,
          ],
          watermark: 2,
          turn_clocks: {},
          turn_loads: {},
        }),
      sendPrompt: vi.fn(async (_sessionId: string, req: { operation_id: string }) => ({
        status: "queued" as const,
        operation_id: req.operation_id,
        message_id: "real-click-msg",
        session_revision: 3,
      })),
      getSession: vi.fn().mockResolvedValue(idle),
      getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });
    setLycaonClientForTest(client);

    const activeChat = { projectId: "proj-1", sessionId: "sess-1" };
    const actions = createShellChatActions({
      appStore,
      recents: stalledRecents(),
      projects: { state: { projects: emptyProjects } } as never,
      readyChat: () => activeChat,
      activeChat: () => activeChat,
      projectDirForChat: () => "/tmp/p",
      reportError: vi.fn(),
    });

    const view = render(() => (
      <div>
        <div data-testid="chat-stream" data-session-id="sess-1" />
        <Composer
          projectId="proj-1"
          sessionId="sess-1"
          sidecarStatus="connected"
          onSend={actions.sendPrompt}
        />
      </div>
    ));

    for (const testid of ["chat-stream", "chat-composer", "composer-send"]) {
      const el = view.getByTestId(testid);
      Object.defineProperty(el, "offsetParent", { configurable: true, get: () => document.body });
    }

    installHarnessDriver();
    const res = await window.__harness!.sendPrompt("real click prompt");
    const sentOpId = vi.mocked(client.sendPrompt).mock.calls[0]?.[1]?.operation_id;
    expect(typeof sentOpId).toBe("string");
    expect(res.error).toBeUndefined();
    expect(res).toMatchObject({
      ok: true,
      sent: "real click prompt",
      messageId: "real-click-msg",
      operationId: sentOpId,
    });
    expect(client.sendPrompt).toHaveBeenCalledOnce();
  });

  it.each([
    {
      name: "pending question",
      props: { askPending: true, askAnswerReady: true },
      expectedAction: "ask-answer",
    },
    {
      name: "approval redirect",
      props: { approvalRedirect: true },
      expectedAction: "approval-reject",
    },
  ] as const)(
    "refuses before clicking when composer send is bound to $name",
    async ({ props, expectedAction }) => {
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
      const appStore = createAppStore();
      appStore.actions.setCurrentSession(idle);
      resetSessionSnapshotReads(appStore);
      bindAppConnection(connectionServicesFixture({ app: appStore }));
      const client = stubClient({
        listSessionMessages: vi.fn().mockResolvedValue({
          messages: [],
          watermark: 0,
          turn_clocks: {},
          turn_loads: {},
        }),
        sendPrompt: vi.fn(),
        getSession: vi.fn().mockResolvedValue(idle),
        getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
        listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
        listWorkflows: vi.fn().mockResolvedValue([]),
        listBlueprints: vi.fn().mockResolvedValue([]),
      });
      setLycaonClientForTest(client);
      const onSend = vi.fn();

      const view = render(() => (
        <div>
          <div data-testid="chat-stream" data-session-id="sess-1" />
          <Composer
            projectId="proj-1"
            sessionId="sess-1"
            sidecarStatus="connected"
            onSend={onSend}
            {...props}
          />
        </div>
      ));

      for (const testid of ["chat-stream", "chat-composer", "composer-send"]) {
        const el = view.getByTestId(testid);
        Object.defineProperty(el, "offsetParent", { configurable: true, get: () => document.body });
      }

      installHarnessDriver();
      const res = await window.__harness!.sendPrompt("ordinary prompt");
      expect(res).toMatchObject({
        ok: false,
        phase: "preflight",
        submitted: false,
        composerAction: expectedAction,
      });
      expect(onSend).not.toHaveBeenCalled();
      expect(client.sendPrompt).not.toHaveBeenCalled();
    },
  );
});
