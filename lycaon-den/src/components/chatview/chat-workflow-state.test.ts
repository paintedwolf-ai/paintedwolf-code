import { createRoot, flush } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createChatWorkflowState } from "./chat-workflow-state.ts";
import type { WorkflowSummary } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";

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
});
