import { createRoot, createSignal, flush } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createChatWorkflowState } from "./chat-workflow-state.ts";
import type { WorkflowSummary } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";

vi.mock("../../platform/connection/app-connection.ts", () => ({
  getLycaonClient: () => null,
}));

function mountWorkflow(input: Parameters<typeof createChatWorkflowState>[0]) {
  return createRoot((dispose) => {
    onTestFinished(dispose);
    return createChatWorkflowState(input);
  });
}

describe("createChatWorkflowState", () => {
  it("derives start proposal from session ui DTO", () => {
    const proposal = {
      workflow_id: "plan",
      workflow_version: "1.0.0",
    };
    const workflow = mountWorkflow({
      appStore: {
        state: {
          currentSession: { ui: { pending_workflow_start: proposal } },
          workflowCatalog: [],
        },
      } as unknown as AppStore,
      sessionId: () => "sess-1",
      projectDir: () => "/repo",
      catalogRun: () => null,
      workflowsOpen: () => false,
      setWorkflowsOpen: vi.fn(),
      scrollToRun: vi.fn(),
      projects: emptyProjects,
      clientOrThrow: () => {
        throw new Error("no client");
      },
    });
    expect(workflow.startProposal()).toEqual(proposal);
  });

  it("clears start proposal after dismiss", () => {
    const workflow = mountWorkflow({
      appStore: {
        state: {
          currentSession: {
            ui: { pending_workflow_start: { workflow_id: "plan" } },
          },
          workflowCatalog: [],
        },
      } as unknown as AppStore,
      sessionId: () => "sess-1",
      projectDir: () => "/repo",
      catalogRun: () => null,
      workflowsOpen: () => false,
      setWorkflowsOpen: vi.fn(),
      scrollToRun: vi.fn(),
      projects: emptyProjects,
      clientOrThrow: () => {
        throw new Error("no client");
      },
    });
    flush(() => workflow.dismissProposal());
    expect(workflow.startProposal()).toBeNull();
  });

  it("arms a catalog workflow without starting a run", () => {
    const onArmed = vi.fn();
    const workflow = mountWorkflow({
      appStore: {
        state: {
          currentSession: null,
          workflowCatalog: [],
        },
      } as unknown as AppStore,
      sessionId: () => "sess-1",
      projectDir: () => "/repo",
      catalogRun: () => null,
      workflowsOpen: () => false,
      setWorkflowsOpen: vi.fn(),
      scrollToRun: vi.fn(),
      projects: emptyProjects,
      clientOrThrow: () => {
        throw new Error("no client");
      },
      onArmed,
    });
    flush(() => workflow.armWorkflow({
      id: "plan",
      version: "1.0.0",
      name: "Plan",
      trigger: "/plan",
    }));
    expect(workflow.armed()).toEqual({
      workflow_id: "plan",
      workflow_version: "1.0.0",
      trigger: "/plan",
      label: "Plan",
    });
    expect(onArmed).toHaveBeenCalledTimes(1);
    flush(() => workflow.armWorkflow({
      id: "plan",
      version: "1.0.0",
      name: "Plan",
      trigger: "/plan",
    }));
    expect(workflow.armed()).toBeNull();
  });

  it("toggles the workflows tab from the session-launcher More path", () => {
    let open = false;
    const setWorkflowsOpen = vi.fn((next: boolean) => {
      open = next;
    });
    const workflow = mountWorkflow({
      appStore: {
        state: {
          currentSession: null,
          workflowCatalog: [],
        },
      } as unknown as AppStore,
      sessionId: () => "sess-1",
      projectDir: () => "/repo",
      catalogRun: () => null,
      workflowsOpen: () => open,
      setWorkflowsOpen,
      scrollToRun: vi.fn(),
      projects: emptyProjects,
      clientOrThrow: () => {
        throw new Error("no client");
      },
    });
    flush(() => workflow.toggleDrawerWithPicker());
    expect(setWorkflowsOpen).toHaveBeenLastCalledWith(true);
    expect(workflow.pickerOpen()).toBe(true);
    flush(() => workflow.toggleDrawerWithPicker());
    expect(setWorkflowsOpen).toHaveBeenLastCalledWith(false);
    expect(workflow.pickerOpen()).toBe(false);
  });

  it("does not clear arm for a catalog run belonging to another session", () => {
    const catalogRun = () =>
      ({
        id: "run-old",
        session_id: "sess-old",
        workflow_id: "plan",
        workflow_version: "1.0.0",
        status: "running",
        current_phase: "intake",
      }) as const;
    const workflow = mountWorkflow({
      appStore: {
        state: {
          currentSession: null,
          workflowCatalog: [],
        },
      } as unknown as AppStore,
      sessionId: () => "sess-new",
      projectDir: () => "/repo",
      catalogRun: () => catalogRun() as never,
      workflowsOpen: () => false,
      setWorkflowsOpen: vi.fn(),
      scrollToRun: vi.fn(),
      projects: emptyProjects,
      clientOrThrow: () => {
        throw new Error("no client");
      },
    });
    flush(() => workflow.setArmed({
      workflow_id: "plan",
      workflow_version: "1.0.0",
      trigger: "/plan",
      label: "Plan",
    }));
    expect(workflow.armed()?.workflow_id).toBe("plan");
  });

  it("keeps an Ask chat from arming or starting a workflow that requires Agent", async () => {
    const summary: WorkflowSummary = {
      id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan", requires_agent: true,
    };
    const clientOrThrow = vi.fn(() => { throw new Error("Workflow cannot start in Ask"); });
    const workflow = mountWorkflow({
      appStore: {
        state: {
          currentSession: { id: "session", mode: "ask", started: true },
          workflowCatalog: [summary],
        },
        actions: {},
      } as unknown as AppStore,
      projects: emptyProjects,
      sessionId: () => "session",
      projectDir: () => "/repo",
      catalogRun: () => null,
      workflowsOpen: () => true,
      setWorkflowsOpen: vi.fn(),
      scrollToRun: vi.fn(),
      clientOrThrow,
    });

    flush(() => workflow.armWorkflow(summary));
    expect(workflow.armed()).toBeNull();
    expect(workflow.error()).toBe("This workflow needs Agent.");

    workflow.startProposalWorkflow({ workflow_id: summary.id, workflow_version: summary.version });
    await vi.waitFor(() => expect(workflow.busy()).toBe(false));
    expect(workflow.error()).toBe("This workflow needs Agent.");
    expect(clientOrThrow).not.toHaveBeenCalled();
  });

  it("loads catalog via catalog-only fetch on openPicker and ignores stale project/client replies", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({
      mode: "agent",
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    const [projectDir, setProjectDir] = createSignal("/repo-a");
    let resolveCatalog!: (items: WorkflowSummary[]) => void;
    const pendingCatalog = new Promise<WorkflowSummary[]>((resolve) => {
      resolveCatalog = resolve;
    });
    const clientA = stubClient({
      getActiveWorkflowRun: vi.fn(),
      listWorkflows: vi.fn(() => pendingCatalog),
    });
    const clientB = stubClient({
      getActiveWorkflowRun: vi.fn(),
      listWorkflows: vi.fn().mockResolvedValue([]),
    });
    let currentClient = clientA;
    const workflow = mountWorkflow({
      appStore,
      projects: [wireProject("/repo-a", "proj-1")],
      sessionId: () => "sess-1",
      projectDir,
      catalogRun: () => null,
      workflowsOpen: () => false,
      setWorkflowsOpen: vi.fn(),
      scrollToRun: vi.fn(),
      clientOrThrow: () => currentClient,
    });

    flush(() => workflow.openPicker());
    expect(clientA.listWorkflows).toHaveBeenCalledWith({ projectId: "proj-1", sessionId: "sess-1" });
    expect(clientA.getActiveWorkflowRun).not.toHaveBeenCalled();

    setProjectDir("/repo-b");
    currentClient = clientB;
    resolveCatalog([{ id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" }]);
    await Promise.resolve();
    await Promise.resolve();
    expect(appStore.state.workflowCatalog).toEqual([]);
  });

  it("populates workflowCatalog on openDrawerWithPicker and skips fetch when already warm", async () => {
    const plan: WorkflowSummary = { id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" };
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({
      mode: "agent",
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    let resolveCatalog!: (items: WorkflowSummary[]) => void;
    const pendingCatalog = new Promise<WorkflowSummary[]>((resolve) => {
      resolveCatalog = resolve;
    });
    const listWorkflows = vi.fn(() => pendingCatalog);
    const client = stubClient({
      getActiveWorkflowRun: vi.fn(),
      listWorkflows,
    });
    let open = false;
    const setWorkflowsOpen = vi.fn((next: boolean) => {
      open = next;
    });
    const workflow = mountWorkflow({
      appStore,
      projects: [wireProject("/repo-a", "proj-1")],
      sessionId: () => "sess-1",
      projectDir: () => "/repo-a",
      catalogRun: () => null,
      workflowsOpen: () => open,
      setWorkflowsOpen,
      scrollToRun: vi.fn(),
      clientOrThrow: () => client,
    });

    flush(() => workflow.openDrawerWithPicker());
    expect(setWorkflowsOpen).toHaveBeenLastCalledWith(true);
    expect(workflow.pickerOpen()).toBe(true);
    expect(listWorkflows).toHaveBeenCalledTimes(1);

    resolveCatalog([plan]);
    await vi.waitFor(() => expect(appStore.state.workflowCatalog).toEqual([plan]));

    // Closing and reopening when catalog is already warm does not refetch.
    flush(() => workflow.toggleDrawerWithPicker());
    expect(setWorkflowsOpen).toHaveBeenLastCalledWith(false);
    expect(workflow.pickerOpen()).toBe(false);
    flush(() => workflow.toggleDrawerWithPicker());
    expect(setWorkflowsOpen).toHaveBeenLastCalledWith(true);
    expect(workflow.pickerOpen()).toBe(true);
    flush(() => workflow.openDrawerWithPicker());
    expect(listWorkflows).toHaveBeenCalledTimes(1);
  });

  it("opens picker and drawer without fetching when sessionId is empty or client is unavailable", () => {
    const appStore = createAppStore();
    const listWorkflows = vi.fn();
    const client = stubClient({ listWorkflows });
    const [sessionId, setSessionId] = createSignal("");
    let clientReady = true;
    let open = false;
    const setWorkflowsOpen = vi.fn((next: boolean) => {
      open = next;
    });
    const workflow = mountWorkflow({
      appStore,
      projects: [wireProject("/repo-a", "proj-1")],
      sessionId,
      projectDir: () => "/repo-a",
      catalogRun: () => null,
      workflowsOpen: () => open,
      setWorkflowsOpen,
      scrollToRun: vi.fn(),
      clientOrThrow: () => {
        if (!clientReady) throw new Error("backend disconnected");
        return client;
      },
    });

    flush(() => workflow.openPicker());
    flush(() => workflow.openDrawerWithPicker());
    flush(() => workflow.toggleDrawerWithPicker());
    expect(listWorkflows).not.toHaveBeenCalled();

    setSessionId("sess-1");
    clientReady = false;
    flush(() => workflow.openPicker());
    flush(() => workflow.openDrawerWithPicker());
    expect(workflow.pickerOpen()).toBe(true);
    expect(listWorkflows).not.toHaveBeenCalled();
  });

  it("discards a pending catalog response if clientOrThrow begins throwing before it settles", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({
      mode: "agent",
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    let resolveCatalog!: (items: WorkflowSummary[]) => void;
    const pendingCatalog = new Promise<WorkflowSummary[]>((resolve) => {
      resolveCatalog = resolve;
    });
    const client = stubClient({
      listWorkflows: vi.fn(() => pendingCatalog),
    });
    let disconnected = false;
    let open = false;
    const workflow = mountWorkflow({
      appStore,
      projects: [wireProject("/repo-a", "proj-1")],
      sessionId: () => "sess-1",
      projectDir: () => "/repo-a",
      catalogRun: () => null,
      workflowsOpen: () => open,
      setWorkflowsOpen: (next) => {
        open = next;
      },
      scrollToRun: vi.fn(),
      clientOrThrow: () => {
        if (disconnected) throw new Error("backend disconnected");
        return client;
      },
    });

    flush(() => workflow.toggleDrawerWithPicker());
    expect(client.listWorkflows).toHaveBeenCalledTimes(1);

    disconnected = true;
    resolveCatalog([{ id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" }]);
    await Promise.resolve();
    await Promise.resolve();
    expect(appStore.state.workflowCatalog).toEqual([]);
  });
});
