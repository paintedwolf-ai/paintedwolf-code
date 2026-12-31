import { bindAppConnection } from "../../platform/connection/app-connection.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { resetSessionSnapshotReads } from "../../api/session-snapshot-refresh.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { syncChatPrefsFromSnapshot } from "../../settings/chat/chat-prefs.ts";
import type { BlueprintSummary, Message, WorkflowRun, WorkflowSummary } from "../../api/types.ts";
import { mergeWorkflowRunsFromMessages, pauseActiveWorkflow, refreshWorkflowCatalog, refreshWorkflowState, startWorkflowForSession, exitActiveWorkflow } from "./workflow-actions.ts";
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
    const plan = { id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" } as WorkflowSummary;
    const hydrating = applySessionTranscriptSnapshot(store, stubClient({
      getActiveWorkflowRun: () => active,
      listSessionWorkflowRuns: async () => ({ runs: [oldRun] }),
      listWorkflows: async () => [plan],
    }), "s1", "/project", { messages: [], watermark: 1, turn_clocks: {}, turn_loads: {} }, []);
    store.actions.applyWorkflowRunEvent({ run: { ...oldRun, revision: 2, status: "paused" } });
    finish(oldRun);
    await hydrating;
    expect(store.state.activeWorkflowRun).toMatchObject({ revision: 2, status: "paused" });
    expect(store.state.workflowCatalog).toEqual([plan]);
    expect(store.state.transcriptWatermark).toBe(1);
  });

  it("shows a run whose record cannot be read as waiting until the run comes again", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const, started: true, root_session_id: "s1",
      id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const known: WorkflowRun = { ...terminalRun, status: "running", ui: { current_phase_label: "Hunting bugs" } };
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: known, workflowRuns: [known], workflowCatalog: [], blueprints: [],
    });
    const refreshing = refreshWorkflowState(store, stubClient({
      getActiveWorkflowRun: async () => known,
      listSessionWorkflowRuns: async () => ({ runs: [known] }),
    }), "s1", "/project", [], { catalog: false, blueprints: false });
    store.actions.applyWorkflowRunEvent({ workflow_run_id: known.id, run_unread: true });
    await refreshing;
    for (const run of [store.state.activeWorkflowRun, store.state.workflowRuns[0]]) {
      expect(run?.ui).toEqual({ current_phase_label: "Hunting bugs", waits_for_unread: "run" });
    }
    store.actions.applyWorkflowRunEvent({ run: known });
    expect(store.state.activeWorkflowRun?.ui?.waits_for_unread).toBeUndefined();
  });

  it("keeps a newer streamed run while still committing fresh catalog on refreshWorkflowState", async () => {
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
    const plan = { id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" } as WorkflowSummary;
    let finish!: (run: WorkflowRun) => void;
    const active = new Promise<WorkflowRun>((resolve) => { finish = resolve; });
    const refreshing = refreshWorkflowState(store, stubClient({
      getActiveWorkflowRun: () => active,
      listSessionWorkflowRuns: async () => ({ runs: [oldRun] }),
      listWorkflows: async () => [plan],
    }), "s1", "/project", []);
    store.actions.applyWorkflowRunEvent({ run: { ...oldRun, revision: 2, status: "paused" } });
    finish(oldRun);
    await refreshing;
    expect(store.state.activeWorkflowRun).toMatchObject({ revision: 2, status: "paused" });
    expect(store.state.workflowCatalog).toEqual([plan]);
  });

  it("drops stale catalog when workflowEventEpoch and backend generation both advance", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "s1",
      id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const oldRun: WorkflowRun = { ...terminalRun, status: "running" };
    const stalePlan = { id: "stale", version: "1.0.0", name: "Stale", trigger: "/stale" } as WorkflowSummary;
    let finish!: (run: WorkflowRun) => void;
    const active = new Promise<WorkflowRun>((resolve) => { finish = resolve; });
    const refreshing = refreshWorkflowState(store, stubClient({
      getActiveWorkflowRun: () => active,
      listSessionWorkflowRuns: async () => ({ runs: [oldRun] }),
      listWorkflows: async () => [stalePlan],
    }), "s1", "/project", []);
    store.actions.applyWorkflowRunEvent({ run: { ...oldRun, revision: 2, status: "paused" } });
    resetSessionSnapshotReads(store.actions);
    finish(oldRun);
    await refreshing;
    expect(store.state.workflowCatalog).toEqual([]);
  });

  it("does not overwrite a newer committed catalog when an older refreshWorkflowState finishes after an epoch bump", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "s1",
      id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const oldRun: WorkflowRun = { ...terminalRun, status: "running" };
    const olderPlan = { id: "older", version: "1.0.0", name: "Older", trigger: "/older" } as WorkflowSummary;
    const newerPlan = { id: "newer", version: "1.0.0", name: "Newer", trigger: "/newer" } as WorkflowSummary;
    let finish!: (run: WorkflowRun) => void;
    const active = new Promise<WorkflowRun>((resolve) => { finish = resolve; });
    const olderRefresh = refreshWorkflowState(store, stubClient({
      getActiveWorkflowRun: () => active,
      listSessionWorkflowRuns: async () => ({ runs: [oldRun] }),
      listWorkflows: async () => [olderPlan],
    }), "s1", "/project", []);
    await refreshWorkflowCatalog(store, stubClient({
      listWorkflows: async () => [newerPlan],
    }), "s1", "/project", []);
    store.actions.applyWorkflowRunEvent({ run: { ...oldRun, revision: 2, status: "paused" } });
    finish(oldRun);
    await olderRefresh;
    expect(store.state.workflowCatalog).toEqual([newerPlan]);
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

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function sessionFixture(id: string, projectId = "proj-1") {
  return {
    mode: "agent" as const,
    started: true,
    root_session_id: id,
    id,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: projectId,
    posture: "build" as const,
    status: "idle" as const,
    created_at: "t",
    activity_at: "t",
    updated_at: "t",
  };
}

describe("refreshWorkflowCatalog", () => {
  const planEntry: WorkflowSummary = { id: "plan", version: "1.0.0", name: "Plan", trigger: "/plan" };
  const reviewEntry: WorkflowSummary = { id: "review", version: "1.0.0", name: "Review", trigger: "/review" };
  const blueprintEntry: BlueprintSummary = {
    id: "bp-1",
    label: "Plan",
    title: "Deploy",
    path: "blueprints/deploy.md",
    status: "approved",
    version: 1,
    updated_at: "t",
  };

  it("fetches only listWorkflows and updates only workflowCatalog", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));
    const existingRun: WorkflowRun = { ...terminalRun, id: "run-keep", session_id: "sess-1", status: "running" };
    store.actions.setWorkflowState("sess-1", store.state.sessionViewEpoch, {
      activeWorkflowRun: existingRun,
      workflowRuns: [existingRun],
      workflowCatalog: [],
      blueprints: [blueprintEntry],
    });
    const epochBefore = store.state.workflowEventEpoch;
    const projects = [wireProject("/tmp/p", "proj-1")];
    const client = stubClient({
      getActiveWorkflowRun: vi.fn(),
      listSessionWorkflowRuns: vi.fn(),
      listBlueprints: vi.fn(),
      listWorkflows: vi.fn().mockResolvedValue([planEntry]),
    });

    await refreshWorkflowCatalog(store, client, "sess-1", "/tmp/p", projects);

    expect(client.listWorkflows).toHaveBeenCalledWith({ projectId: "proj-1", sessionId: "sess-1" });
    expect(client.getActiveWorkflowRun).not.toHaveBeenCalled();
    expect(client.listSessionWorkflowRuns).not.toHaveBeenCalled();
    expect(client.listBlueprints).not.toHaveBeenCalled();
    expect(store.state.workflowCatalog).toEqual([planEntry]);
    expect(store.state.activeWorkflowRun).toEqual(existingRun);
    expect(store.state.workflowRuns).toEqual([existingRun]);
    expect(store.state.blueprints).toEqual([blueprintEntry]);
    expect(store.state.workflowEventEpoch).toBe(epochBefore);
  });

  it("does not supersede an in-flight full refreshWorkflowState and preserves newer catalog", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));
    const projects = [wireProject("/tmp/p", "proj-1")];

    const fullActive = deferred<WorkflowRun>();
    const fullRuns = deferred<{ runs: WorkflowRun[] }>();
    const fullCatalog = deferred<WorkflowSummary[]>();
    const fullBlueprints = deferred<BlueprintSummary[]>();
    const pickerCatalog = deferred<WorkflowSummary[]>();

    const fullClient = stubClient({
      getActiveWorkflowRun: vi.fn(() => fullActive.promise),
      listSessionWorkflowRuns: vi.fn(() => fullRuns.promise),
      listWorkflows: vi.fn(() => fullCatalog.promise),
      listBlueprints: vi.fn(() => fullBlueprints.promise),
    });
    const pickerClient = stubClient({
      getActiveWorkflowRun: vi.fn(),
      listSessionWorkflowRuns: vi.fn(),
      listBlueprints: vi.fn(),
      listWorkflows: vi.fn(() => pickerCatalog.promise),
    });

    const fullRefresh = refreshWorkflowState(store, fullClient, "sess-1", "/tmp/p", projects);
    const pickerRefresh = refreshWorkflowCatalog(store, pickerClient, "sess-1", "/tmp/p", projects);

    pickerCatalog.resolve([reviewEntry]);
    await pickerRefresh;
    expect(store.state.workflowCatalog).toEqual([reviewEntry]);
    expect(pickerClient.getActiveWorkflowRun).not.toHaveBeenCalled();

    const freshRun: WorkflowRun = { ...terminalRun, id: "run-fresh", session_id: "sess-1", status: "running" };
    fullActive.resolve(freshRun);
    fullRuns.resolve({ runs: [freshRun] });
    fullCatalog.resolve([planEntry]);
    fullBlueprints.resolve([blueprintEntry]);
    await fullRefresh;

    expect(store.state.activeWorkflowRun).toEqual(freshRun);
    expect(store.state.workflowRuns).toEqual([freshRun]);
    expect(store.state.blueprints).toEqual([blueprintEntry]);
    expect(store.state.workflowCatalog).toEqual([reviewEntry]);
  });

  it("ignores a stale picker catalog response after a newer full refresh completes", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));
    const projects = [wireProject("/tmp/p", "proj-1")];

    const stalePicker = deferred<WorkflowSummary[]>();
    const pickerClient = stubClient({
      listWorkflows: vi.fn(() => stalePicker.promise),
    });
    const freshRun: WorkflowRun = { ...terminalRun, id: "run-newer", session_id: "sess-1", status: "running" };
    const fullClient = stubClient({
      getActiveWorkflowRun: vi.fn().mockResolvedValue(freshRun),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [freshRun] }),
      listWorkflows: vi.fn().mockResolvedValue([reviewEntry]),
      listBlueprints: vi.fn().mockResolvedValue([blueprintEntry]),
    });

    const pickerRefresh = refreshWorkflowCatalog(store, pickerClient, "sess-1", "/tmp/p", projects);
    await refreshWorkflowState(store, fullClient, "sess-1", "/tmp/p", projects);
    expect(store.state.workflowCatalog).toEqual([reviewEntry]);

    stalePicker.resolve([planEntry]);
    await pickerRefresh;

    expect(store.state.workflowCatalog).toEqual([reviewEntry]);
    expect(store.state.activeWorkflowRun).toEqual(freshRun);
    expect(store.state.blueprints).toEqual([blueprintEntry]);
  });

  it("does not abort in-flight transcript hydration when picker loads catalog", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));
    const projects = [wireProject("/tmp/p", "proj-1")];
    const activeRun = deferred<WorkflowRun>();
    const hydrateCatalog = deferred<WorkflowSummary[]>();
    const pickerCatalog = deferred<WorkflowSummary[]>();

    const hydrateClient = stubClient({
      getActiveWorkflowRun: vi.fn(() => activeRun.promise),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn(() => hydrateCatalog.promise),
      listBlueprints: vi.fn().mockResolvedValue([blueprintEntry]),
    });
    const pickerClient = stubClient({
      listWorkflows: vi.fn(() => pickerCatalog.promise),
    });

    const hydrating = applySessionTranscriptSnapshot(
      store,
      hydrateClient,
      "sess-1",
      "/tmp/p",
      { messages: [], watermark: 4, turn_clocks: {}, turn_loads: {} },
      projects,
    );
    const pickerRefresh = refreshWorkflowCatalog(store, pickerClient, "sess-1", "/tmp/p", projects);

    pickerCatalog.resolve([reviewEntry]);
    await pickerRefresh;
    expect(store.state.workflowCatalog).toEqual([reviewEntry]);

    const freshRun: WorkflowRun = { ...terminalRun, id: "run-hydrated", session_id: "sess-1", status: "running" };
    activeRun.resolve(freshRun);
    hydrateCatalog.resolve([planEntry]);
    await hydrating;

    expect(store.state.activeWorkflowRun).toEqual(freshRun);
    expect(store.state.blueprints).toEqual([blueprintEntry]);
    expect(store.state.workflowCatalog).toEqual([reviewEntry]);
    expect(store.state.transcriptWatermark).toBe(4);
  });

  it("ignores stale catalog response after session switch", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));
    const projects = [wireProject("/tmp/p", "proj-1")];
    const pendingCatalog = deferred<WorkflowSummary[]>();
    const client = stubClient({
      listWorkflows: vi.fn(() => pendingCatalog.promise),
    });

    const refreshing = refreshWorkflowCatalog(store, client, "sess-1", "/tmp/p", projects);
    store.actions.setCurrentSession(sessionFixture("sess-2", "proj-2"));
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));

    pendingCatalog.resolve([planEntry]);
    await refreshing;

    expect(store.state.workflowCatalog).toEqual([]);
  });

  it("ignores stale catalog response after backend reset", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));
    const projects = [wireProject("/tmp/p", "proj-1")];
    const pendingCatalog = deferred<WorkflowSummary[]>();
    const client = stubClient({
      listWorkflows: vi.fn(() => pendingCatalog.promise),
    });

    const refreshing = refreshWorkflowCatalog(store, client, "sess-1", "/tmp/p", projects);
    resetSessionSnapshotReads(store.actions);

    pendingCatalog.resolve([planEntry]);
    await refreshing;

    expect(store.state.workflowCatalog).toEqual([]);
  });

  it("preserves existing workflowCatalog on transient listWorkflows error", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession(sessionFixture("sess-1", "proj-1"));
    store.actions.setWorkflowState("sess-1", store.state.sessionViewEpoch, {
      activeWorkflowRun: undefined,
      workflowRuns: [],
      workflowCatalog: [planEntry],
      blueprints: [],
    });
    const pendingCatalog = deferred<WorkflowSummary[]>();
    const client = stubClient({
      listWorkflows: vi.fn(() => pendingCatalog.promise),
    });

    const refreshing = refreshWorkflowCatalog(store, client, "sess-1", "/tmp/p", [wireProject("/tmp/p", "proj-1")]);
    pendingCatalog.reject(new Error("transient catalog error"));
    await refreshing;

    expect(store.state.workflowCatalog).toEqual([planEntry]);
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

  it("aborts without rereading or retrying when the backend generation resets during the initial exit", async () => {
    const conflict = new LycaonApiError("moved", 409, "workflow_revision_conflict");
    const newGenRun: WorkflowRun = { ...planRun, id: "run-new-gen", revision: 5 };
    let rejectFirst!: (err: unknown) => void;
    const exitWorkflowRun = vi.fn().mockImplementationOnce(
      () => new Promise<WorkflowRun>((_resolve, reject) => { rejectFirst = reject; }),
    );
    const getActiveWorkflowRun = vi.fn().mockResolvedValue(newGenRun);
    const client = stubClient({
      exitWorkflowRun,
      getActiveWorkflowRun,
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [newGenRun] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: planRun, workflowRuns: [planRun], workflowCatalog: [], blueprints: [],
    });

    const pending = exitActiveWorkflow(store, client, "s1", "/project", []);
    resetSessionSnapshotReads(store.actions);
    rejectFirst(conflict);

    await expect(pending).rejects.toBe(conflict);
    expect(exitWorkflowRun).toHaveBeenCalledTimes(1);
    expect(getActiveWorkflowRun).not.toHaveBeenCalled();
    expect(store.state.workflowRuns.map((run) => run.id)).toEqual(["run-plan"]);
  });

  it("aborts without a second exit or parent lookup when the backend generation resets during catalog reread", async () => {
    const conflict = new LycaonApiError("moved", 409, "workflow_revision_conflict");
    const childRun: WorkflowRun = { ...planRun, id: "run-child", parent_run_id: "run-parent", revision: 5 };
    let resolveReread!: (run: WorkflowRun) => void;
    let rereadStarted!: () => void;
    const onRereadStarted = new Promise<void>((resolve) => { rereadStarted = resolve; });
    let activeCalls = 0;
    const exitWorkflowRun = vi.fn().mockRejectedValueOnce(conflict);
    const getActiveWorkflowRun = vi.fn(() => {
      if (++activeCalls === 1) return Promise.resolve(planRun);
      rereadStarted();
      return new Promise<WorkflowRun>((resolve) => { resolveReread = resolve; });
    });
    const getWorkflowRun = vi.fn();
    const client = stubClient({
      exitWorkflowRun,
      getActiveWorkflowRun,
      getWorkflowRun,
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [planRun] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: planRun, workflowRuns: [planRun], workflowCatalog: [], blueprints: [],
    });

    const pending = exitActiveWorkflow(store, client, "s1", "/project", []);
    await onRereadStarted;
    resetSessionSnapshotReads(store.actions);
    resolveReread(childRun);

    await expect(pending).rejects.toBe(conflict);
    expect(exitWorkflowRun).toHaveBeenCalledTimes(1);
    expect(getWorkflowRun).not.toHaveBeenCalled();
  });

  it("stops walking parent runs and aborts retry when the backend generation resets during parent lookup", async () => {
    const conflict = new LycaonApiError("ended", 409, "workflow_run_not_active");
    const childRun: WorkflowRun = { ...planRun, id: "run-child", workflow_id: "research", parent_run_id: "run-parent", revision: 1 };
    const parentRun: WorkflowRun = { ...planRun, id: "run-parent", parent_run_id: "run-grandparent", revision: 4 };
    let resolveParent!: (run: WorkflowRun) => void;
    let parentLookupStarted!: () => void;
    const onParentLookupStarted = new Promise<void>((resolve) => { parentLookupStarted = resolve; });
    const exitWorkflowRun = vi.fn().mockRejectedValueOnce(conflict);
    const getWorkflowRun = vi.fn((id: string) => {
      if (id === "run-parent") {
        parentLookupStarted();
        return new Promise<WorkflowRun>((resolve) => { resolveParent = resolve; });
      }
      return Promise.resolve(planRun);
    });
    const client = stubClient({
      exitWorkflowRun,
      getActiveWorkflowRun: vi.fn().mockResolvedValue(childRun),
      getWorkflowRun,
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [planRun] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });
    const store = createAppStore();
    store.actions.setCurrentSession({ mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" });
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: planRun, workflowRuns: [planRun], workflowCatalog: [], blueprints: [],
    });

    const pending = exitActiveWorkflow(store, client, "s1", "/project", []);
    await onParentLookupStarted;
    resetSessionSnapshotReads(store.actions);
    resolveParent(parentRun);

    await expect(pending).rejects.toBe(conflict);
    expect(getWorkflowRun).toHaveBeenCalledTimes(1);
    expect(getWorkflowRun).toHaveBeenCalledWith("run-parent");
    expect(exitWorkflowRun).toHaveBeenCalledTimes(1);
  });

  it("aborts a named-target reread without retrying or publishing stale success across a generation reset", async () => {
    const conflict = new LycaonApiError("moved", 409, "workflow_revision_conflict");
    const ended: WorkflowRun = { ...planRun, status: "complete", revision: 4 };
    let resolveReread!: (run: WorkflowRun) => void;
    let rereadStarted!: () => void;
    const onRereadStarted = new Promise<void>((resolve) => { rereadStarted = resolve; });
    const exitWorkflowRun = vi.fn().mockRejectedValueOnce(conflict);
    const getWorkflowRun = vi.fn(() => {
      rereadStarted();
      return new Promise<WorkflowRun>((resolve) => { resolveReread = resolve; });
    });
    const client = stubClient({
      exitWorkflowRun,
      getWorkflowRun,
      getActiveWorkflowRun: vi.fn().mockResolvedValue(null),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });
    const store = createAppStore();

    const pending = exitActiveWorkflow(store, client, "s1", "/project", [], undefined, planRun);
    await onRereadStarted;
    resetSessionSnapshotReads(store.actions);
    resolveReread(ended);

    await expect(pending).rejects.toBe(conflict);
    expect(exitWorkflowRun).toHaveBeenCalledTimes(1);
    expect(getWorkflowRun).toHaveBeenCalledWith("run-plan");
  });
});

describe("post-mutation refresh isolation", () => {
  it("reports startWorkflowForSession success and retries only refresh when refresh fails", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const, started: true, root_session_id: "s1", id: "s1",
      owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1",
      posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const startedRun: WorkflowRun = { ...terminalRun, id: "run-started", status: "running" };
    const startWorkflowRun = vi.fn().mockResolvedValue(startedRun);
    const refreshErr = new Error("refresh network drop");
    const getActiveWorkflowRun = vi.fn().mockRejectedValue(refreshErr);
    const onRefreshError = vi.fn();
    const client = stubClient({
      startWorkflowRun,
      getActiveWorkflowRun,
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [startedRun] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });

    const run = await startWorkflowForSession(
      store,
      client,
      "s1",
      "/project",
      [],
      { operation_id: "op-1", workflow_id: "implement", workflow_version: "1.0.0" },
      { onRefreshError },
    );

    expect(run).toEqual(startedRun);
    expect(startWorkflowRun).toHaveBeenCalledTimes(1);
    expect(getActiveWorkflowRun).toHaveBeenCalledTimes(2);
    expect(onRefreshError).toHaveBeenCalledTimes(1);
    expect(onRefreshError).toHaveBeenCalledWith(refreshErr);
  });

  it("still rejects startWorkflowForSession when the start command itself is refused", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const, started: true, root_session_id: "s1", id: "s1",
      owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1",
      posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const refused = new LycaonApiError("forbidden", 403, "forbidden");
    const onRefreshError = vi.fn();
    const client = stubClient({
      startWorkflowRun: vi.fn().mockRejectedValue(refused),
      getActiveWorkflowRun: vi.fn().mockResolvedValue(undefined),
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });

    await expect(
      startWorkflowForSession(
        store,
        client,
        "s1",
        "/project",
        [],
        { operation_id: "op-2", workflow_id: "implement", workflow_version: "1.0.0" },
        { onRefreshError },
      ),
    ).rejects.toBe(refused);
    expect(onRefreshError).not.toHaveBeenCalled();
  });

  it("reports pauseActiveWorkflow success and retries only refresh when refresh fails", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const, started: true, root_session_id: "s1", id: "s1",
      owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1",
      posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    });
    const running: WorkflowRun = { ...terminalRun, id: "run-active", status: "running" };
    store.actions.setWorkflowState("s1", store.state.sessionViewEpoch, {
      activeWorkflowRun: running, workflowRuns: [running], workflowCatalog: [], blueprints: [],
    });
    const pauseWorkflowRun = vi.fn().mockResolvedValue({ ...running, status: "paused" });
    const refreshErr = new Error("refresh timeout");
    const getActiveWorkflowRun = vi.fn().mockRejectedValue(refreshErr);
    const onRefreshError = vi.fn();
    const client = stubClient({
      pauseWorkflowRun,
      getActiveWorkflowRun,
      listSessionWorkflowRuns: vi.fn().mockResolvedValue({ runs: [running] }),
      listWorkflows: vi.fn().mockResolvedValue([]),
      listBlueprints: vi.fn().mockResolvedValue([]),
    });

    await pauseActiveWorkflow(store, client, "s1", "/project", [], { onRefreshError });

    expect(pauseWorkflowRun).toHaveBeenCalledTimes(1);
    expect(getActiveWorkflowRun).toHaveBeenCalledTimes(2);
    expect(onRefreshError).toHaveBeenCalledTimes(1);
    expect(onRefreshError).toHaveBeenCalledWith(refreshErr);
  });
});
