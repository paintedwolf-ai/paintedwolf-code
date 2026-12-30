// @vitest-environment jsdom
import { flush } from "solid-js";
import { fireEvent, render, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Composer } from "../../test/composer-view-fixture.tsx";
import { stubClient } from "../../test/client-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createShellChatActions } from "../shell/shell-chat-actions.ts";
import { bindAppConnection, setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { resetSessionSnapshotReads } from "../../api/session-snapshot-refresh.ts";
import { resetComposerAttachmentsForTests } from "../../chat/composer/composer-attachment-store.ts";
import { resetComposerDocumentStoreForTests, stageComposerMutation } from "../../chat/composer/composer-document-store.ts";
import { resetComposerDraftsForTests } from "../../chat/composer/composer-drafts.ts";
import { mockAttachmentCapabilities } from "../../api/mocks/fixtures.ts";
import { setPreflightReport } from "../../platform/persistence/preflight-report.ts";
import type { WorkflowRun } from "../../api/types.ts";

describe("Composer /exit with staged attachments", () => {
  const projectId = "proj-exit";
  const sessionId = "sess-exit";

  beforeEach(() => {
    vi.clearAllMocks();
    resetComposerDocumentStoreForTests();
    resetComposerAttachmentsForTests();
    resetComposerDraftsForTests();
  });

  afterEach(() => {
    setLycaonClientForTest(null);
    resetComposerDocumentStoreForTests();
    resetComposerAttachmentsForTests();
    resetComposerDraftsForTests();
  });

  it("clears only the /exit text when ending a workflow and sends staged file attachments with the next message", async () => {
    const appStore = createAppStore();
    const session = {
      id: sessionId,
      project_id: projectId,
      root_session_id: sessionId,
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      mode: "agent" as const,
      started: true,
      posture: "build" as const,
      status: "idle" as const,
      created_at: "2026-01-01T00:00:00Z",
      activity_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };
    appStore.actions.setCurrentSession(session);
    resetSessionSnapshotReads(appStore);
    bindAppConnection(connectionServicesFixture({ app: appStore }));
    setPreflightReport({
      overall: "ok",
      probes: [],
      attachment_capabilities: mockAttachmentCapabilities,
    });
    const activeRun: WorkflowRun = {
      id: "run-1",
      session_id: sessionId,
      workflow_id: "plan",
      workflow_version: "1",
      current_phase: "plan",
      status: "running",
      revision: 3,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    };
    appStore.actions.setWorkflowState(sessionId, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: activeRun,
      workflowRuns: [activeRun],
      workflowCatalog: [],
      blueprints: [],
    });

    const exitedRun: WorkflowRun = { ...activeRun, status: "canceled", revision: 4 };
    const exitWorkflowRun = vi.fn(async () => exitedRun);
    const sendPrompt = vi.fn(async (_sessionId: string, request: { operation_id: string }) => ({
      status: "queued" as const,
      operation_id: request.operation_id,
      message_id: "msg-next",
      session_revision: 2,
    }));
    const client = stubClient({
      exitWorkflowRun,
      sendPrompt,
      getSession: vi.fn(async () => session),
      getActiveWorkflowRun: vi.fn(async () => null),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [exitedRun] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });
    setLycaonClientForTest(client);

    const actions = createShellChatActions({
      appStore,
      recents: {
        record: vi.fn(async () => undefined),
        recordSessionActivity: vi.fn(async () => undefined),
        touch: vi.fn(async () => undefined),
      } as never,
      projects: { state: { projects: [] } } as never,
      readyChat: () => ({ projectId, sessionId }),
      activeChat: () => ({ projectId, sessionId }),
      projectDirForChat: () => "/tmp/project",
      reportError: vi.fn(),
    });

    const view = render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={projectId}
        sessionId={sessionId}
        onSend={actions.sendPrompt}
      />
    ));

    const blobId = "1".repeat(64);
    const staged = await stageComposerMutation({ projectId, sessionId }, [
      {
        id: "att-notes",
        kind: "text",
        name: "notes.txt",
        mime: "text/plain",
        byteLength: 12,
        blobId,
        preview: "notes",
      },
    ]);
    expect(staged).toEqual({ ok: true });
    flush();
    await waitFor(() => expect(view.getAllByTestId("composer-attachment-chip")).toHaveLength(1));

    // Send /exit while the file is attached: workflow exits, text clears, file remains staged.
    const input = view.getByTestId("chat-composer") as HTMLTextAreaElement;
    fireEvent.input(input, { target: { value: "/exit" } });
    flush();
    fireEvent.click(view.getByTestId("composer-send"));

    await waitFor(() => expect(exitWorkflowRun).toHaveBeenCalledWith("run-1", { expected_revision: 3 }));
    await waitFor(() => expect(input.value).toBe(""));
    expect(sendPrompt).not.toHaveBeenCalled();
    expect(view.getAllByTestId("composer-attachment-chip")).toHaveLength(1);

    // Send the next message: the preserved file attachment goes out with it.
    fireEvent.input(input, { target: { value: "Review this file" } });
    flush();
    fireEvent.click(view.getByTestId("composer-send"));

    await waitFor(() => expect(sendPrompt).toHaveBeenCalledTimes(1));
    expect(sendPrompt).toHaveBeenCalledWith(
      sessionId,
      expect.objectContaining({
        text: "Review this file",
        attachments: [expect.objectContaining({ blob_id: blobId })],
      }),
    );
  });
});
