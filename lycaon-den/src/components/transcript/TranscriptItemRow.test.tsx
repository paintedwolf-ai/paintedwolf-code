import "../../test/document-outbox-fixture.ts";
import { cleanup, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import type { Blueprint, BlueprintMeta, WorkflowRun } from "../../api/types.ts";
import { blueprintCardViewFromMeta } from "../../blueprint/blueprint-card-view.ts";
import { resetBlueprintWorkspaceOffersForTests } from "../../blueprint/blueprint-workspace-modal.ts";
import { deferred } from "../../chat/session/session-lifecycle-test-fixture.ts";
import { clearTranscriptEntryMemory } from "../../chat/transcript/presentation/transcript-entry.ts";
import type { DisplayTranscriptItem } from "../../chat/transcript/projection/transcript-item-model.ts";
import { overlayRel } from "../../platform/files/overlay-dir.ts";
import { createAppStore, INITIAL_APP_STATE } from "../../store/app-state.ts";
import { required } from "../../test/at.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { sha256Hex } from "../../test/sha256.ts";
import { catalogSession } from "../../test/worktree-catalog.ts";
import { createChatBlueprintState, type ChatBlueprintState } from "../blueprint/chat-blueprint-state.ts";
import { TranscriptItemRow } from "./TranscriptItemRow.tsx";

const getClient = vi.hoisted(() => vi.fn<() => LycaonClient | null>());
vi.mock("../../platform/connection/app-connection.ts", async original => ({
  ...(await original<typeof import("../../platform/connection/app-connection.ts")>()),
  getLycaonClient: getClient,
}));

afterEach(() => {
  cleanup();
  getClient.mockReset();
  clearTranscriptEntryMemory();
  resetBlueprintWorkspaceOffersForTests();
  vi.restoreAllMocks();
});

const path = overlayRel("blueprints", "plan.md");
const project = wireProject("/work/project");
const session = catalogSession("chat", project.id);
const initial = "---\ntitle: Plan\n---\n\n## Goal\n\nAlpha\n";
const revised = "---\ntitle: Plan\n---\n\n## Goal\n\nBravo\n";

function mountPlan(wireContent: string) {
  const meta: BlueprintMeta = {
    blueprint_path: path, blueprint_title: "Plan", revision: 1, revision_key: "rev-1",
    status: "awaiting_approval", phase: "ready", phase_label: "Ready",
    show_actions: true, collapsed: false, can_approve: true,
  };
  const item: DisplayTranscriptItem = {
    kind: "blueprint_card", key: "row", meta, content: wireContent, view: blueprintCardViewFromMeta(meta),
  };
  const catalog = [{ id: "plan", version: "1", name: "Plan", supports_blueprints: true }];
  let run: WorkflowRun = {
    id: "run", session_id: session.id, workflow_id: "plan", workflow_version: "1",
    status: "running", revision: 1, current_phase: "approve", blueprint_path: path,
    created_at: project.created_at, updated_at: project.created_at,
    ui: { current_phase_label: "Review", human_approval_awaiting: true, plan_revision_at: "rev-1" },
  };
  const store = createAppStore({
    ...INITIAL_APP_STATE, currentSession: session, activeWorkflowRun: run, workflowCatalog: catalog,
  });
  const plan: Blueprint = {
    id: "plan-1", project_id: project.id, path, title: "Plan", content: initial,
    status: "draft", version: 1, updated_at: project.created_at,
    tasks: [{ id: "task-1", title: "Task 1", files: ["**/*"], default: true }],
  };
  const load = deferred<Blueprint>();
  const getBlueprint = vi.fn(async () => ({ ...plan })).mockReturnValueOnce(load.promise);
  const approveBlueprint = vi.fn<LycaonClient["approveBlueprint"]>(async (_project, _id, body) => {
    if (body.content_digest !== sha256Hex(plan.content)) {
      throw new LycaonApiError("conflict", 409, "blueprint_content_conflict");
    }
    run = { ...run, current_phase: "execute", revision: 2, ui: { current_phase_label: "Execute" } };
    return { ...plan, status: "approved" };
  });
  const client = stubClient({
    getBlueprint, approveBlueprint,
    listBlueprints: async () => [{ id: plan.id, path, title: plan.title, status: plan.status,
      version: plan.version, updated_at: plan.updated_at }],
    getActiveWorkflowRun: async () => run,
    listSessionWorkflowRuns: async () => ({ runs: [run] }),
    listWorkflows: async () => catalog,
  });
  getClient.mockReturnValue(client);

  let state: ChatBlueprintState | undefined;
  const submissions: Promise<void>[] = [];
  render(() => {
    state = createChatBlueprintState({
      appStore: store, projects: [project], sessionId: () => session.id, projectDir: () => "/work/project",
      catalogRun: () => store.state.activeWorkflowRun, catalog: () => store.state.workflowCatalog,
      clientOrThrow: () => client, withWorkflow: fn => { submissions.push(fn()); },
      workflowsOpen: () => false, setWorkflowsOpen: vi.fn(), onOpenFiles: vi.fn(), exitWorkflow: vi.fn(),
    });
    return <TranscriptItemRow item={() => item} messages={[]} messageById={() => new Map()}
      reviewTurns={() => new Map()} visibleTurnActive={false} sessionId={session.id}
      projectId={project.id} blueprint={state} />;
  });
  const blueprint = required<ChatBlueprintState>(state);
  const approve = vi.spyOn(blueprint, "approve");
  const card = screen.getByTestId("blueprint-card");
  const body = () => screen.getByTestId("blueprint-card-body").textContent;
  const click = () => {
    screen.getByTestId("blueprint-approve").click();
    expect(submissions).toHaveLength(1);
    return required(submissions.shift());
  };
  const expectSubmission = (n: number, text: string) => {
    expect(approve).toHaveBeenNthCalledWith(n, path, { reviewedContent: text });
    expect(approveBlueprint).toHaveBeenCalledTimes(n);
    expect(approveBlueprint).toHaveBeenNthCalledWith(n, project.id, plan.id, {
      workflow_run_id: run.id, expected_revision: 1, content_digest: sha256Hex(text),
    });
    expect(screen.getByTestId("blueprint-card")).toBe(card);
  };
  const expectBlocked = async (prior: number) => {
    const button = screen.getByTestId("blueprint-approve");
    button.click();
    await Promise.allSettled(submissions);
    expect(approve).toHaveBeenCalledTimes(prior);
    expect(submissions).toHaveLength(0);
    expect(approveBlueprint).toHaveBeenCalledTimes(prior);
    expect(button.matches(":disabled")).toBe(true);
    button.focus();
    expect(document.activeElement).not.toBe(button);
  };
  return { plan, load, blueprint, body, click, expectSubmission, store, expectBlocked, getBlueprint };
}

it("displays and approves the plan loaded after the transcript row mounted", async () => {
  const row = mountPlan("");
  expect(row.blueprint.blueprintContentFor(path)).toBeNull();
  row.load.resolve({ ...row.plan });
  await waitFor(() => expect(row.blueprint.blueprintContentFor(path)).toBe(initial));
  await waitFor(() => expect(row.body()).toContain("Alpha"));
  await row.click();
  row.expectSubmission(1, initial);
  expect(row.store.state.activeWorkflowRun?.current_phase).toBe("execute");
});

it("replaces the reviewed text after a conflict and sends the revision only on a new click", async () => {
  const row = mountPlan(initial);
  row.load.resolve({ ...row.plan });
  await waitFor(() => expect(row.blueprint.blueprintContentFor(path)).toBe(initial));
  await waitFor(() => expect(row.body()).toContain("Alpha"));
  row.plan.content = revised;
  await expect(row.click()).rejects.toBeInstanceOf(Error);
  await waitFor(() => expect(row.blueprint.blueprintContentFor(path)).toBe(revised));
  expect(row.store.state.activeWorkflowRun?.current_phase).toBe("approve");
  row.expectSubmission(1, initial);
  await waitFor(() => expect(row.body()).toContain("Bravo"));
  expect(row.body()).not.toContain("Alpha");
  await row.click();
  row.expectSubmission(2, revised);
  expect(row.store.state.activeWorkflowRun?.current_phase).toBe("execute");
});

it("blocks approval of hidden wire text through a failed initial read until retry succeeds", async () => {
  const row = mountPlan(initial);
  await waitFor(() => expect(row.getBlueprint).toHaveBeenCalledOnce());
  expect(row.body()).not.toContain("Alpha");
  await row.expectBlocked(0);
  row.load.reject(new Error("offline"));
  await waitFor(() => expect(row.blueprint.blueprintLoadingFor(path)).toBe(false));
  await row.expectBlocked(0);

  row.plan.content = revised;
  screen.getByTestId("blueprint-retry").click();
  await waitFor(() => expect(row.body()).toContain("Bravo"));
  expect(row.body()).not.toContain("Alpha");
  await row.click();
  row.expectSubmission(1, revised);
});

it("shows the message's title while the file is unavailable, then the title that belongs to the loaded text", async () => {
  const row = mountPlan(initial);
  const title = () => screen.getByRole("heading", { level: 3 }).textContent;
  await waitFor(() => expect(row.getBlueprint).toHaveBeenCalledOnce());
  row.load.reject(new Error("offline"));
  const retry = await screen.findByTestId("blueprint-retry");
  expect(title()).toBe("Plan");

  row.plan.title = "Renamed plan";
  row.plan.content = revised.replace("title: Plan", "title: Renamed plan");
  retry.click();
  await waitFor(() => expect(row.body()).toContain("Bravo"));
  expect(title()).toBe("Renamed plan");
});

it("keeps a conflicted preview read-only through a failed reload and a held retry", async () => {
  const row = mountPlan(initial);
  row.load.resolve({ ...row.plan });
  await waitFor(() => expect(row.blueprint.blueprintContentFor(path)).toBe(initial));
  await waitFor(() => expect(row.body()).toContain("Alpha"));

  row.plan.content = revised;
  const reload = deferred<Blueprint>();
  row.getBlueprint.mockReturnValueOnce(reload.promise);
  await expect(row.click()).rejects.toBeInstanceOf(Error);
  await waitFor(() => expect(row.getBlueprint).toHaveBeenCalledTimes(2));
  expect(row.body()).toContain("Alpha");
  await row.expectBlocked(1);
  reload.reject(new Error("offline"));
  const retry = await screen.findByTestId("blueprint-retry");
  await row.expectBlocked(1);

  const retryRead = deferred<Blueprint>();
  row.getBlueprint.mockReturnValueOnce(retryRead.promise);
  retry.click();
  await waitFor(() => expect(row.getBlueprint).toHaveBeenCalledTimes(3));
  await row.expectBlocked(1);
  retryRead.resolve({ ...row.plan });
  await waitFor(() => expect(row.body()).toContain("Bravo"));
  expect(row.body()).not.toContain("Alpha");
  await row.click();
  row.expectSubmission(2, revised);
});

async function expectShownBeforeApproval(text: string) {
  await waitFor(() => expect(screen.getByTestId("blueprint-approve").matches(":enabled")).toBe(true));
  expect(screen.queryByTestId("blueprint-card-body")?.textContent ?? "").toContain(text);
}

async function collapsePlan() {
  screen.getByTestId("blueprint-card-toggle").click();
  await waitFor(() => expect(screen.queryByTestId("blueprint-card-body")).toBeNull());
}

it("opens the first plan even if the loading card was collapsed, then permits approval while folded", async () => {
  const row = mountPlan("");
  await waitFor(() => expect(row.getBlueprint).toHaveBeenCalledOnce());
  await collapsePlan();
  await row.expectBlocked(0);
  row.load.resolve({ ...row.plan });
  await expectShownBeforeApproval("Alpha");
  await collapsePlan();
  await row.click();
  row.expectSubmission(1, initial);
});

it("reopens a folded preview for the new bytes after a conflict before accepting another click", async () => {
  const row = mountPlan(initial);
  row.load.resolve({ ...row.plan });
  await expectShownBeforeApproval("Alpha");
  row.plan.content = revised;
  const reload = deferred<Blueprint>();
  row.getBlueprint.mockReturnValueOnce(reload.promise);
  await expect(row.click()).rejects.toBeInstanceOf(Error);
  await waitFor(() => expect(row.getBlueprint).toHaveBeenCalledTimes(2));
  await collapsePlan();
  await row.expectBlocked(1);
  reload.resolve({ ...row.plan });
  await expectShownBeforeApproval("Bravo");
  expect(row.body()).not.toContain("Alpha");
  row.expectSubmission(1, initial);
  await row.click();
  row.expectSubmission(2, revised);
});
