// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { Composer, typeDraft } from "../../test/composer-view-fixture.tsx";
import { ChatView } from "./ChatView.tsx";
import { ChatTabChromeProvider } from "../../chat/composer/chat-tab-chrome.tsx";
import { stubClient, type ClientStubs } from "../../test/client-fixture.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { mockAttachmentCapabilities } from "../../api/mocks/fixtures.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { toolApprovalFixture } from "../../chat/checkpoint/approval-test-fixtures.ts";
import { resetComposerDocumentStoreForTests, stageComposerMutation } from "../../chat/composer/composer-document-store.ts";
import type { ComposerSendPayload } from "./Composer.tsx";
import type { AttachmentUploadResponse, WorkflowSummary } from "../../api/types.ts";

const SESSION = "sess-1";
const PROJECT = "proj-1";

const planWorkflow: WorkflowSummary = {
  id: "plan",
  version: "1.0.0",
  name: "Plan",
  icon: "route",
  featured: true,
  trigger: "/plan",
};

function mountChat(clientStubs: ClientStubs = {}) {
  setLycaonClientForTest(stubClient(clientStubs));
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  appStore.actions.setCurrentSession({
    mode: "agent" as const,
    started: true,
    root_session_id: SESSION,
    id: SESSION,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: PROJECT,
    workspace_path: "/tmp/p",
    posture: "build",
    status: "idle",
    created_at: "t",
    activity_at: "t",
    updated_at: "t",
  });
  flush();
  const onSend = vi.fn(async (_payload: ComposerSendPayload) => true);
  render(() => (
    <ChatTabChromeProvider sessionKey={SESSION}>
      <ChatView
        appStore={appStore}
        recents={createRecentsStore()}
        projects={mockProjectsStore([wireProject("/tmp/p", PROJECT)])}
        projectId={PROJECT}
        projectDir="/tmp/p"
        sessionId={SESSION}
        hasInitialPrompt={false}
        surfaceActive={true}
        onOpenWorker={() => {}}
        onOpenFiles={() => {}}
        onSend={onSend}
        onStop={() => {}}
      />
    </ChatTabChromeProvider>
  ));
  return {
    appStore,
    onSend,
    composer: () => screen.getByTestId("chat-composer") as HTMLTextAreaElement,
  };
}

function pressEnter(input: HTMLTextAreaElement) {
  input.dispatchEvent(
    new KeyboardEvent("keydown", {
      key: "Enter",
      code: "Enter",
      bubbles: true,
      cancelable: true,
    }),
  );
  flush();
}

afterEach(() => {
  cleanup();
  resetComposerDocumentStoreForTests();
  vi.restoreAllMocks();
});

describe("Composer redirect attachment preservation and pending paste submit guard", () => {
  it("preserves exact staged chip across approval direction without routing it into approval and delivers it once on next ordinary send", async () => {
    const pasted = "x".repeat(mockAttachmentCapabilities.auto_attach_paste_bytes);
    const blobId = "a".repeat(64);
    const uploadAttachment = vi.fn(async (): Promise<AttachmentUploadResponse> => ({
      blob_id: blobId,
      filename: "Pasted text.txt",
      mime: "text/plain",
      kind: "text",
      bytes: pasted.length,
    }));
    const resolveCheckpoint = vi.fn(
      async (_sessionId: string, _checkpointId: string, _body: Record<string, unknown>) => undefined,
    );
    const { appStore, onSend, composer } = mountChat({ uploadAttachment, resolveCheckpoint });

    appStore.actions.setPendingCheckpoints(SESSION, appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, [{
      checkpointId: "cp-1",
      sessionId: SESSION,
      kind: "tool_approval",
      status: "pending",
      issuedAt: "t",
      tool_approval: toolApprovalFixture({ tool: "request_tools", title: "Approve request_tools", command: "mkdir" }),
    }]);
    flush();

    const input = composer();
    fireEvent.focus(input);
    fireEvent.paste(input, { clipboardData: { items: [], getData: () => pasted } });
    flush();

    expect(await screen.findByTestId("composer-attachment-chip")).toBeTruthy();
    await waitFor(() => expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false));

    // Submit approval direction text: must resolve checkpoint without attachments and keep staged chip intact.
    typeDraft(input, "Use scratch directory instead");
    fireEvent.click(screen.getByTestId("composer-send"));
    flush();

    await waitFor(() => expect(resolveCheckpoint).toHaveBeenCalledOnce());
    const resolutionArg = resolveCheckpoint.mock.calls[0]?.[2] as Record<string, unknown>;
    expect(resolutionArg).toMatchObject({ action: "reject", guidance: "Use scratch directory instead" });
    expect(resolutionArg.attachments).toBeUndefined();
    expect(onSend).not.toHaveBeenCalled();
    await waitFor(() => expect(input.value).toBe(""));
    expect(screen.getByTestId("composer-attachment-chip")).toBeTruthy();

    // Clear the resolved checkpoint and send an ordinary prompt: exact staged chip arrives once and is then cleared.
    appStore.actions.setPendingCheckpoints(SESSION, appStore.state.sessionViewEpoch, appStore.state.checkpointEventEpoch, []);
    flush();

    typeDraft(input, "Continue with notes");
    fireEvent.click(screen.getByTestId("composer-send"));
    flush();

    await waitFor(() => expect(onSend).toHaveBeenCalledOnce());
    expect(onSend.mock.calls[0]?.[0]).toMatchObject({
      text: "Continue with notes",
      attachments: [expect.objectContaining({ blob_id: blobId })],
      attachmentLabels: ["Pasted text.txt"],
    });
    await waitFor(() => expect(screen.queryByTestId("composer-attachment-chip")).toBeNull());

    // Subsequent ordinary send must NOT resend the already-consumed chip.
    typeDraft(input, "Follow-up");
    fireEvent.click(screen.getByTestId("composer-send"));
    flush();
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(2));
    expect(onSend.mock.calls[1]?.[0]?.attachments).toBeUndefined();
  });

  it("preserves exact staged chip across bare /plan workflow arm and delivers it once on next ordinary send", async () => {
    const pasted = "y".repeat(mockAttachmentCapabilities.auto_attach_paste_bytes);
    const blobId = "b".repeat(64);
    const uploadAttachment = vi.fn(async (): Promise<AttachmentUploadResponse> => ({
      blob_id: blobId,
      filename: "Pasted text.txt",
      mime: "text/plain",
      kind: "text",
      bytes: pasted.length,
    }));
    const { appStore, onSend, composer } = mountChat({ uploadAttachment });
    appStore.actions.setWorkflowState(SESSION, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: undefined,
      workflowRuns: [],
      workflowCatalog: [planWorkflow],
      blueprints: [],
    });
    flush();

    const input = composer();
    fireEvent.focus(input);
    fireEvent.paste(input, { clipboardData: { items: [], getData: () => pasted } });
    flush();

    expect(await screen.findByTestId("composer-attachment-chip")).toBeTruthy();
    await waitFor(() => expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false));

    typeDraft(input, "/plan");
    fireEvent.click(screen.getByTestId("composer-send"));
    flush();

    await waitFor(() => expect(screen.getByTestId("workflow-arm-chip")).toBeTruthy());
    expect(onSend).not.toHaveBeenCalled();
    await waitFor(() => expect(input.value).toBe(""));
    expect(screen.getByTestId("composer-attachment-chip")).toBeTruthy();

    typeDraft(input, "Ship it");
    fireEvent.click(screen.getByTestId("composer-send"));
    flush();

    await waitFor(() => expect(onSend).toHaveBeenCalledOnce());
    expect(onSend.mock.calls[0]?.[0]).toMatchObject({
      text: "/plan Ship it",
      attachments: [expect.objectContaining({ blob_id: blobId })],
      attachmentLabels: ["Pasted text.txt"],
    });
    await waitFor(() => expect(screen.queryByTestId("composer-attachment-chip")).toBeNull());
  });

  it("clears only submitted parts owned by the attempt and preserves later text and chips added during async completion", async () => {
    let finishSend!: () => void;
    const onSend = vi.fn(
      () => new Promise<{ consumed: "all" }>((resolve) => { finishSend = () => resolve({ consumed: "all" }); }),
    );
    setLycaonClientForTest(stubClient({}));

    render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={PROJECT}
        sessionId={SESSION}
        onSend={onSend}
      />
    ));

    const firstChip = {
      id: "att-1",
      kind: "text" as const,
      name: "first.txt",
      mime: "text/plain",
      byteLength: 12,
      blobId: "1".repeat(64),
      preview: "first",
    };
    const laterChip = {
      id: "att-2",
      kind: "text" as const,
      name: "later.txt",
      mime: "text/plain",
      byteLength: 12,
      blobId: "2".repeat(64),
      preview: "later",
    };
    await stageComposerMutation({ projectId: PROJECT, sessionId: SESSION }, [firstChip]);
    flush();

    const input = screen.getByTestId("chat-composer") as HTMLTextAreaElement;
    typeDraft(input, "first message");
    fireEvent.click(screen.getByTestId("composer-send"));
    flush();
    await waitFor(() => expect(onSend).toHaveBeenCalledOnce());

    // While the first send is still awaiting, user types newer text and stages a newer chip.
    typeDraft(input, "newer message");
    await stageComposerMutation({ projectId: PROJECT, sessionId: SESSION }, [laterChip]);
    flush();

    finishSend();
    await waitFor(() => {
      const chips = screen.getAllByTestId("composer-attachment-chip");
      expect(chips).toHaveLength(1);
    });
    // Later text and later chip survive; only the submitted chip was removed.
    expect(input.value).toBe("newer message");
    expect(screen.getByTestId("composer-attachment-chip").textContent).toContain("later.txt");
  });

  it("blocks Enter during pending paste upload via the shared submit guard, then allows submit after upload succeeds", async () => {
    let finishUpload!: (receipt: AttachmentUploadResponse) => void;
    const uploadAttachment = vi.fn(
      () => new Promise<AttachmentUploadResponse>((resolve) => { finishUpload = resolve; }),
    );
    setLycaonClientForTest(stubClient({ uploadAttachment }));

    const onSend = vi.fn();
    render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={PROJECT}
        sessionId={SESSION}
        onSend={onSend}
      />
    ));

    const input = screen.getByTestId("chat-composer") as HTMLTextAreaElement;
    input.focus();
    fireEvent.focus(input);
    typeDraft(input, "keep this ask");
    const pasted = "z".repeat(mockAttachmentCapabilities.auto_attach_paste_bytes);
    fireEvent.paste(input, { clipboardData: { items: [], getData: () => pasted } });
    flush();

    expect(screen.getByTestId("composer-pasted-text-upload").getAttribute("aria-busy")).toBe("true");
    expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(true);

    // Pressing Enter while upload is pending must NOT submit.
    pressEnter(input);
    expect(onSend).not.toHaveBeenCalled();

    // Once upload succeeds, Enter submits both the text and the uploaded attachment.
    const blobId = "c".repeat(64);
    finishUpload({
      blob_id: blobId,
      filename: "Pasted text.txt",
      mime: "text/plain",
      kind: "text",
      bytes: pasted.length,
    });
    await screen.findByTestId("composer-attachment-chip");
    await waitFor(() => expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false));

    pressEnter(input);
    await waitFor(() => expect(onSend).toHaveBeenCalledOnce());
    expect(onSend.mock.calls[0]?.[0]).toMatchObject({
      text: "keep this ask",
      attachments: [expect.objectContaining({ blob_id: blobId })],
      attachmentLabels: ["Pasted text.txt"],
    });
  });

  it("keeps Enter blocked after paste upload fails until the failed upload is removed", async () => {
    let failUpload!: (error: Error) => void;
    const uploadAttachment = vi.fn(
      () => new Promise<AttachmentUploadResponse>((_resolve, reject) => { failUpload = reject; }),
    );
    setLycaonClientForTest(stubClient({ uploadAttachment }));

    const onSend = vi.fn();
    render(() => (
      <Composer
        sidecarStatus="connected"
        projectId={PROJECT}
        sessionId={SESSION}
        onSend={onSend}
      />
    ));

    const input = screen.getByTestId("chat-composer") as HTMLTextAreaElement;
    input.focus();
    fireEvent.focus(input);
    typeDraft(input, "keep this ask");
    const pasted = "q".repeat(mockAttachmentCapabilities.auto_attach_paste_bytes);
    fireEvent.paste(input, { clipboardData: { items: [], getData: () => pasted } });
    flush();

    failUpload(new Error("upload 503"));
    await waitFor(() =>
      expect(screen.getByTestId("composer-pasted-text-upload").getAttribute("aria-busy")).toBeNull(),
    );
    expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(true);

    // Pressing Enter while failed upload chip remains must stay blocked.
    pressEnter(input);
    expect(onSend).not.toHaveBeenCalled();

    // Removing the failed upload chip re-enables Enter to submit the remaining text.
    const uploadChip = screen.getByTestId("composer-pasted-text-upload");
    const removeButton = uploadChip.querySelector("button[aria-label^='Remove']") as HTMLButtonElement;
    expect(removeButton).toBeTruthy();
    fireEvent.click(removeButton);
    flush();

    await waitFor(() => expect(screen.queryByTestId("composer-pasted-text-upload")).toBeNull());
    expect((screen.getByTestId("composer-send") as HTMLButtonElement).disabled).toBe(false);

    pressEnter(input);
    await waitFor(() => expect(onSend).toHaveBeenCalledOnce());
    expect(onSend.mock.calls[0]?.[0]).toMatchObject({ text: "keep this ask" });
    expect(onSend.mock.calls[0]?.[0]?.attachments).toBeUndefined();
  });
});
