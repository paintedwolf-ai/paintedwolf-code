import { bindAppConnection } from "../../platform/connection/app-connection.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { resetSessionSnapshotReads } from "../../api/session-snapshot-refresh.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { syncChatPrefsFromSnapshot } from "../../settings/chat/chat-prefs.ts";
import type { Message, WorkflowRun } from "../../api/types.ts";
import { mergeWorkflowRunsFromMessages, refreshWorkflowState, startWorkflowForSession, exitActiveWorkflow } from "./workflow-actions.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";
import { LycaonApiError } from "../../api/http.ts";
import { setDraftSessionMode } from "../session/session-mode-state.ts";
import { applySessionTranscriptSnapshot } from "../session/session-transcript-hydrate.ts";

const terminalRun: WorkflowRun = {
  id: "run-old",
  session_id: "s1",
  workflow_id: "implement",
  workflow_version: "1.0.0",
  revision: 1,
  attach_policy: "session_create",
  status: "complete",
  current_phase: "boot",
  created_at: "t",
  updated_at: "t",
};

it("binds the current draft mode when starting a workflow by request", async () => {
  syncChatPrefsFromSnapshot();
  const store = createAppStore();
  store.actions.setCurrentSession({
    id: "s1", root_session_id: "s1", owner_person_id: "person", project_id: "p1",
    posture: "build", mode: "agent", started: false, status: "idle",
    created_at: "t", activity_at: "t", updated_at: "t",
  });
  setDraftSessionMode(store, "s1", "ask");
  const startWorkflowRun = vi.fn().mockResolvedValue(terminalRun);
  const client = stubClient({
    startWorkflowRun,
    getActiveWorkflowRun: async () => undefined,
    listSessionWorkflowRuns: async () => ({ runs: [] }),
    listWorkflows: async () => [],
  });
  await startWorkflowForSession(store, client, "s1", "/project", [], {
    operation_id: "read-workflow", workflow_id: "inspect", workflow_version: "1",
  });
  expect(startWorkflowRun).toHaveBeenCalledWith("s1", {
    mode: "ask", operation_id: "read-workflow", workflow_id: "inspect", workflow_version: "1",
  });
  expect(store.state.currentSession).toMatchObject({ mode: "ask", started: true });
});

describe("mergeWorkflowRunsFromMessages", () => {
  it("returns list unchanged when leaf already resolves", async () => {
    const runs = [terminalRun];
    const client = stubClient({ getWorkflowRun: vi.fn() });
    const out = await mergeWorkflowRunsFromMessages(
      client,
      [{ id: "m1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "hi", workflow_run_id: "run-old", created_at: "t" }],
      runs,
    );
    expect(out).toEqual(runs);
    expect(client.getWorkflowRun).not.toHaveBeenCalled();
  });

  it("fetches runs referenced on messages when list/active omit them", async () => {
    const client = stubClient({
      getWorkflowRun: vi.fn().mockResolvedValue(terminalRun),
    });
    const messages: Message[] = [
      { id: "m1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "hi", workflow_run_id: "run-old", created_at: "t" },
    ];
    const out = await mergeWorkflowRunsFromMessages(client, messages, []);
    expect(out).toEqual([terminalRun]);
    expect(client.getWorkflowRun).toHaveBeenCalledWith("run-old");
  });

  it("hydrates missing transcript runs even when an active leaf resolves", async () => {
    const referenced = { ...terminalRun, id: "run-referenced" };
    const client = stubClient({
      getWorkflowRun: vi.fn().mockResolvedValue(referenced),
    });
    const messages: Message[] = [
      {
        id: "m1",
        role: "user",
        origin: "user",
        authority: "user",
        trust_tier: "trusted",
        content: "hi",
        workflow_run_id: referenced.id,
        created_at: "t",
      },
    ];
    const out = await mergeWorkflowRunsFromMessages(client, messages, [terminalRun]);
    expect(out.map((run) => run.id)).toContain(referenced.id);
    expect(client.getWorkflowRun).toHaveBeenCalledWith(referenced.id);
  });
});

describe("refreshWorkflowState", () => {
  it("does not let a background follow-up supersede the foreground refresh", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "b", id: "b", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    let finish!: (run: WorkflowRun) => void;
    const active = new Promise<WorkflowRun>((resolve) => { finish = resolve; });
    const options = { catalog: false, history: false, blueprints: false };
    const foreground = refreshWorkflowState(store, stubClient({ getActiveWorkflowRun: () => active }), "b", "/project", [], options);
    await refreshWorkflowState(store, stubClient({ getActiveWorkflowRun: async () => undefined }), "a", "/project", [], options);
    finish({ ...terminalRun, session_id: "b", id: "foreground" });
    await foreground;
    expect(store.state.activeWorkflowRun?.id).toBe("foreground");
  });

  it("keeps streamed run state while a transcript baseline hydrates", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    const oldRun: WorkflowRun = { ...terminalRun, status: "running" };
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: oldRun, workflowRuns: [oldRun], workflowCatalog: [], blueprints: [],
    });
    let finish!: (run: WorkflowRun) => void;
    const active = new Promise<WorkflowRun>((resolve) => { finish = resolve; });
    const hydrating = applySessionTranscriptSnapshot(store, stubClient({
      getActiveWorkflowRun: () => active,
      listSessionWorkflowRuns: async () => ({ runs: [oldRun] }),
      listWorkflows: async () => [],
    }), "s1", "/project", { messages: [], watermark: 1, turn_clocks: {}, turn_loads: {} }, []);
    store.actions.applyWorkflowRunEvent({ run: { ...oldRun, revision: 2, status: "paused" } });
    finish(oldRun);
    await hydrating;
    expect(store.state.activeWorkflowRun).toMatchObject({ revision: 2, status: "paused" });
    expect(store.state.transcriptWatermark).toBe(1);
  });

  it("keeps a newer streamed run when an earlier refresh completes", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "s1",
      id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const oldRun: WorkflowRun = { ...terminalRun, status: "running" };
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: oldRun, workflowRuns: [oldRun], workflowCatalog: [], blueprints: [],
    });
    let finish!: (run: WorkflowRun) => void;
    const active = new Promise<WorkflowRun>((resolve) => { finish = resolve; });
    const refreshing = refreshWorkflowState(store, stubClient({ getActiveWorkflowRun: () => active }),
      "s1", "/project", [], { catalog: false, history: false, blueprints: false });
    const updated = { ...oldRun, revision: 2, status: "paused" as const };
    store.actions.applyWorkflowRunEvent({ run: updated });
    finish(oldRun);
    await refreshing;
    expect(store.state.activeWorkflowRun).toMatchObject({ revision: 2, status: "paused" });
    expect(store.state.workflowRuns[0]).toMatchObject({ revision: 2, status: "paused" });
  });

  it("loads active run without catalog prefetch", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession({
      mode: "agent" as const,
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
    const projects = createProjectsStore(() => null, {
      onProjectEvent: () => () => {},
    });
    projects.load([wireProject("/tmp/p", "proj-1")]);
    bindAppConnection(connectionServicesFixture({ projects: projects }));
    const client = stubClient({
      getActiveWorkflowRun: vi.fn().mockResolvedValue({
        id: "run-1",
        session_id: "sess-1",
        workflow_id: "implement",
        workflow_version: "1.0.0",
        revision: 1,
        attach_policy: "session_create",
        status: "running",
        current_phase: "boot",
        created_at: "t",
        updated_at: "t",
      }),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });

    await refreshWorkflowState(appStore, client, "sess-1", "/tmp/p", emptyProjects, {
      catalog: false,
      history: false,
      blueprints: false,
    });
    expect(client.getActiveWorkflowRun).toHaveBeenCalledTimes(1);
    expect(appStore.state.activeWorkflowRun?.id).toBe("run-1");
  });

  it("preserves an already-loaded workflow catalog when listWorkflows fails", async () => {
    const appStore = createAppStore();
    const existing = { id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" };
    appStore.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "sess-1", id: "sess-1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    appStore.actions.setWorkflowState("sess-1", appStore.state.sessionViewEpoch, {
      activeWorkflowRun: undefined,
      workflowRuns: [],
      workflowCatalog: [existing],
      blueprints: [],
    });
    const client = stubClient({
      getActiveWorkflowRun: vi.fn().mockResolvedValue(undefined),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockRejectedValue(new Error("transient catalog error")),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });

    await refreshWorkflowState(appStore, client, "sess-1", "/tmp/p", emptyProjects);
    expect(appStore.state.workflowCatalog).toEqual([existing]);
  });
});

describe("startWorkflowForSession", () => {
  it("binds replacement to the run revision the UI reviewed", async () => {
    const appStore = createAppStore();
    const active = {
      ...terminalRun,
      id: "run-active",
      status: "running" as const,
      revision: 4,
    };
    appStore.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    appStore.actions.setWorkflowState("s1", appStore.state.sessionViewEpoch, {
      activeWorkflowRun: active,
      workflowRuns: [active],
      workflowCatalog: [],
      blueprints: [],
    });
    const startWorkflowRun = vi.fn().mockResolvedValue(active);
    const client = stubClient({
      startWorkflowRun,
      getActiveWorkflowRun: vi.fn().mockResolvedValue(active),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [active] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });

    await startWorkflowForSession(appStore, client, "s1", "/tmp/p", emptyProjects, {
      workflow_id: "plan",
      workflow_version: "1.0.0",
    });

    expect(startWorkflowRun).toHaveBeenCalledWith("s1", {
      operation_id: expect.any(String),
      workflow_id: "plan",
      workflow_version: "1.0.0",
      replace_run_id: "run-active",
      expected_revision: 4,
    });
  });
});


describe("workflow mutation backend changes", () => {
  it.each(["start", "exit"] as const)("does not refresh a replacement backend after %s settles", async (action) => {
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    let finish!: (run: WorkflowRun) => void;
    const mutation = new Promise<WorkflowRun>((resolve) => { finish = resolve; });
    const client = stubClient({
      startWorkflowRun: vi.fn(() => mutation),
      exitWorkflowRun: vi.fn(() => mutation),
      getActiveWorkflowRun: vi.fn(),
    });
    const pending = action === "start"
      ? startWorkflowForSession(store, client, "s1", "/project", [], { workflow_id: "implement", workflow_version: "1.0.0" })
      : exitActiveWorkflow(store, client, "s1", "/project", [], undefined, terminalRun);
    resetSessionSnapshotReads(store.actions);
    finish(terminalRun);
    await expect(pending).resolves.toEqual(terminalRun);
    expect(client.getActiveWorkflowRun).not.toHaveBeenCalled();
  });
});

describe("exitActiveWorkflow on a stale view", () => {
  const planRun: WorkflowRun = { ...terminalRun, id: "run-plan", workflow_id: "plan", status: "running", revision: 2 };
  const exitClient = (exitWorkflowRun: ReturnType<typeof vi.fn>, current: WorkflowRun) => stubClient({
    exitWorkflowRun,
    getWorkflowRun: vi.fn().mockResolvedValue(current),
    getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
    listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
    listWorkflows: vi.fn().mockResolvedValue([]),
    listBlueprints: vi.fn().mockResolvedValue([]),
  });

  it("exits the same run again at its current revision", async () => {
    const advanced = { ...planRun, revision: 5 };
    const exited = { ...advanced, status: "canceled" as const, revision: 6 };
    const exitWorkflowRun = vi.fn()
      .mockRejectedValueOnce(new LycaonApiError("moved", 409, "workflow_revision_conflict"))
      .mockResolvedValueOnce(exited);
    const client = exitClient(exitWorkflowRun, advanced);

    await expect(exitActiveWorkflow(createAppStore(), client, "s1", "/project", [], undefined, planRun)).resolves.toEqual(exited);
    expect(exitWorkflowRun.mock.calls.map(([id, body]) => [id, body.expected_revision])).toEqual([["run-plan", 2], ["run-plan", 5]]);
  });

  it("settles without a second exit when the run already ended", async () => {
    const ended = { ...planRun, status: "complete" as const, revision: 3 };
    const exitWorkflowRun = vi.fn().mockRejectedValue(new LycaonApiError("ended", 409, "workflow_run_not_active"));
    const client = exitClient(exitWorkflowRun, ended);

    await expect(exitActiveWorkflow(createAppStore(), client, "s1", "/project", [], undefined, planRun)).resolves.toEqual(ended);
    expect(exitWorkflowRun).toHaveBeenCalledTimes(1);
  });

  it("exits the host's catalog run when a typed /exit named a stale run", async () => {
    const ambient: WorkflowRun = { ...terminalRun, id: "run-ambient", workflow_id: "build", status: "canceled" };
    const child: WorkflowRun = { ...planRun, id: "run-child", workflow_id: "research", parent_run_id: "run-plan", revision: 1 };
    const plan = { ...planRun, revision: 7, parent_run_id: "run-host-ambient" };
    const hostAmbient: WorkflowRun = { ...terminalRun, id: "run-host-ambient", status: "paused_on_child" };
    const exited = { ...plan, status: "canceled" as const };
    const exitWorkflowRun = vi.fn()
      .mockRejectedValueOnce(new LycaonApiError("ended", 409, "workflow_run_not_active"))
      .mockResolvedValueOnce(exited);
    const runs = new Map([[plan.id, plan], [hostAmbient.id, hostAmbient]]);
    const client = stubClient({
      exitWorkflowRun,
      getActiveWorkflowRun: vi.fn().mockResolvedValue(child),
      getWorkflowRun: vi.fn((id: string) => Promise.resolve(runs.get(id))),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: ambient, workflowRuns: [ambient], workflowCatalog: [], blueprints: [],
    });

    await expect(exitActiveWorkflow(store, client, "s1", "/project", [])).resolves.toEqual(exited);
    expect(exitWorkflowRun.mock.calls.map(([id, body]) => [id, body.expected_revision])).toEqual([["run-ambient", 1], ["run-plan", 7]]);
  });

  it("leaves a typed /exit settled when the host has only the ambient run", async () => {
    const ambient: WorkflowRun = { ...terminalRun, id: "run-ambient", status: "canceled" };
    const exitWorkflowRun = vi.fn().mockRejectedValue(new LycaonApiError("ended", 409, "workflow_run_not_active"));
    const client = stubClient({
      exitWorkflowRun,
      getActiveWorkflowRun: vi.fn().mockResolvedValue({ ...terminalRun, id: "run-new-ambient", status: "running" }),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: ambient, workflowRuns: [ambient], workflowCatalog: [], blueprints: [],
    });

    await expect(exitActiveWorkflow(store, client, "s1", "/project", [])).resolves.toBeNull();
    expect(exitWorkflowRun).toHaveBeenCalledTimes(1);
  });

  it("reports any other refusal", async () => {
    const refusal = new LycaonApiError("denied", 403, "forbidden");
    const client = exitClient(vi.fn().mockRejectedValue(refusal), planRun);

    await expect(exitActiveWorkflow(createAppStore(), client, "s1", "/project", [], undefined, planRun)).rejects.toBe(refusal);
    expect(client.getWorkflowRun).not.toHaveBeenCalled();
  });
});
