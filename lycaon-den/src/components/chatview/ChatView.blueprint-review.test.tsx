import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ChatView } from "./ChatView.tsx";
import { ChatTabChromeProvider } from "../../chat/composer/chat-tab-chrome.tsx";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { overlayRel } from "../../platform/files/overlay-dir.ts";
import { resetBlueprintWorkspaceOffersForTests } from "../../blueprint/blueprint-workspace-modal.ts";
import type { WorkflowRun } from "../../api/types.ts";

vi.mock("../../files/components/ProjectFilesView.tsx", () => ({
  ProjectFilesView: () => <div data-testid="project-files-view" />,
}));

const SESSION = "sess-bp-1";
const PROJECT = "proj-bp-1";
const BLUEPRINT_PATH = overlayRel("blueprints", "plan-review.md");

function mountBlueprintChat(onSend: (payload: { text: string }) => Promise<boolean> | boolean) {
  setLycaonClientForTest(stubClient({}));
  const appStore = createAppStore();
  appStore.actions.setSidecarStatus("connected");
  appStore.actions.setCurrentSession({
    mode: "agent",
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
  const activeRun: WorkflowRun = {
    id: "run-bp-1",
    session_id: SESSION,
    project_id: PROJECT,
    workflow_id: "plan",
    workflow_version: "1.0.0",
    revision: 1,
    status: "running",
    current_phase: "review",
    start_message_id: "m-1",
    blueprint_path: BLUEPRINT_PATH,
    created_at: "t",
    updated_at: "t",
    ui: {
      current_phase_label: "Waiting for your approval",
      human_approval_awaiting: true,
      plan_revision_at: "2026-01-01T00:00:00Z",
    },
  };
  const workflowCatalog = [{
    id: "plan",
    version: "1.0.0",
    name: "Plan",
    icon: "route",
    featured: true,
    supports_blueprints: true,
    trigger: "/plan",
  }];
  const blueprints = [{
    id: "bp-1",
    label: "Review Plan",
    path: BLUEPRINT_PATH,
    title: "Review Plan",
    status: "draft" as const,
    version: 1,
    updated_at: "2026-01-01T00:00:00Z",
  }];
  appStore.actions.setWorkflowState(SESSION, appStore.state.sessionViewEpoch, {
    activeWorkflowRun: activeRun,
    workflowRuns: [activeRun],
    workflowCatalog,
    blueprints,
  });
  flush();

  const openFreshRevision = () => {
    const nextRun: WorkflowRun = {
      ...activeRun,
      revision: activeRun.revision + 1,
      ui: {
        current_phase_label: "Waiting for your approval",
        human_approval_awaiting: true,
        plan_revision_at: "2026-01-01T00:01:00Z",
      },
    };
    appStore.actions.setWorkflowState(SESSION, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: nextRun,
      workflowRuns: [nextRun],
      workflowCatalog,
      blueprints,
    });
    flush();
  };

  const mounted = render(() => (
    <ChatTabChromeProvider sessionKey={SESSION}>
      <ChatView
        appStore={appStore}
        recents={createRecentsStore()}
        projects={mockProjectsStore([wireProject("/tmp/p", PROJECT)])}
        projectId={PROJECT}
        projectDir="/tmp/p"
        sessionId={SESSION}
        hasInitialPrompt={false}
        surfaceActive
        onOpenWorker={() => {}}
        onOpenFiles={() => {}}
        onSend={onSend as never}
        onStop={() => {}}
      />
    </ChatTabChromeProvider>
  ));
  return { appStore, openFreshRevision, unmount: mounted.unmount };
}

describe("ChatView blueprint review request changes", () => {
  beforeEach(() => {
    resetBlueprintWorkspaceOffersForTests();
  });

  afterEach(() => {
    setLycaonClientForTest(null);
    resetBlueprintWorkspaceOffersForTests();
  });

  it("keeps the review modal open and preserves request text when sending is refused", async () => {
    const onSend = vi.fn(async () => false);
    const { unmount } = mountBlueprintChat(onSend);

    expect(screen.getByTestId("blueprint-review-modal")).toBeTruthy();

    fireEvent.click(screen.getByTestId("blueprint-review-request-changes"));
    const input = (await screen.findByTestId("blueprint-review-changes-input")) as HTMLTextAreaElement;
    flush(() => fireEvent.input(input, { target: { value: "Keep the rollback step" } }));
    fireEvent.click(screen.getByTestId("blueprint-review-changes-send"));

    await waitFor(() => expect(onSend).toHaveBeenCalledWith(expect.objectContaining({ text: "Keep the rollback step" })));
    await waitFor(() => expect(input.disabled).toBe(false));
    expect(screen.getByTestId("blueprint-review-modal")).toBeTruthy();
    expect(screen.getByTestId("blueprint-review-changes-form")).toBeTruthy();
    expect(input.value).toBe("Keep the rollback step");
    unmount();
  });

  it("closes only the review modal instance the accepted request came from", async () => {
    const resolvers: Array<(accepted: boolean) => void> = [];
    const onSend = vi.fn(() => new Promise<boolean>((resolve) => { resolvers.push(resolve); }));
    const { openFreshRevision, unmount } = mountBlueprintChat(onSend);

    expect(screen.getByTestId("blueprint-review-modal")).toBeTruthy();
    fireEvent.click(screen.getByTestId("blueprint-review-request-changes"));
    const input = (await screen.findByTestId("blueprint-review-changes-input")) as HTMLTextAreaElement;
    flush(() => fireEvent.input(input, { target: { value: "First review edit" } }));
    fireEvent.click(screen.getByTestId("blueprint-review-changes-send"));
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(1));

    // Close the first review window and open a fresh one before the first send resolves.
    fireEvent.click(screen.getByTestId("blueprint-review-close"));
    flush();
    expect(screen.queryByTestId("blueprint-review-modal")).toBeNull();
    openFreshRevision();
    expect(screen.getByTestId("blueprint-review-modal")).toBeTruthy();

    // Resolve the stale first request and let the outer callback settle completely.
    resolvers[0]!(true);
    for (let i = 0; i < 8; i++) await Promise.resolve();
    flush();
    expect(screen.getByTestId("blueprint-review-modal")).toBeTruthy();

    // Deferred same-instance control: a request from the fresh instance keeps it open while pending
    // and closes it once its own deferred send resolves.
    fireEvent.click(screen.getByTestId("blueprint-review-request-changes"));
    const freshInput = (await screen.findByTestId("blueprint-review-changes-input")) as HTMLTextAreaElement;
    flush(() => fireEvent.input(freshInput, { target: { value: "Fresh review edit" } }));
    fireEvent.click(screen.getByTestId("blueprint-review-changes-send"));
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(2));
    expect(screen.getByTestId("blueprint-review-modal")).toBeTruthy();

    resolvers[1]!(true);
    await waitFor(() => expect(screen.queryByTestId("blueprint-review-modal")).toBeNull());
    unmount();
  });

  it("closes the review modal once the change request is accepted", async () => {
    const onSend = vi.fn(async () => true);
    const { unmount } = mountBlueprintChat(onSend);

    expect(screen.getByTestId("blueprint-review-modal")).toBeTruthy();
    fireEvent.click(screen.getByTestId("blueprint-review-request-changes"));
    const input = (await screen.findByTestId("blueprint-review-changes-input")) as HTMLTextAreaElement;
    flush(() => fireEvent.input(input, { target: { value: "Tighten acceptance checks" } }));
    fireEvent.click(screen.getByTestId("blueprint-review-changes-send"));

    await waitFor(() => expect(onSend).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.queryByTestId("blueprint-review-modal")).toBeNull());
    unmount();
  });
});
