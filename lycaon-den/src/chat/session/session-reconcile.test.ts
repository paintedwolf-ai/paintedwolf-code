import { bindAppConnection } from "../../platform/connection/app-connection.ts";
import { connectionServicesFixture } from "../../test/connection-services-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { reconcileActiveScope } from "./session-reconcile.ts";
import { applyMessageEvent } from "../transcript/projection/message-events.ts";
import { LycaonApiError } from "../../api/http.ts";
import { emptyProjects } from "../../test/projects-fixture.ts";
import type { ActivityEvent, Message, Session, SessionBootstrap } from "../../api/types.ts";

function bootstrap(
  session: Session,
  messages: Message[] = [],
  watermark = 0,
): SessionBootstrap {
  return {
    event_cursor: "",
    session,
    transcript: {
      messages,
      watermark,
      turn_clocks: {},
      turn_loads: {},
    },
    progress: { steps: [], revision: 0 },
    turn_clock: { session_id: session.id, active_ms: 0, work_ms: 0, running: false },
    findings: { findings: [], revision: 0 },
    queue: { queue_items: [], hold: false, sending: false, revision: 0 },
    coordinator: {},
    background_outputs: [],
    previews: [],
    workers: [],
    checkpoints: [],
  };
}

describe("reconcileActiveScope", () => {
  it("reconciles authoritative mode on a chat without a workspace root", async () => {
    const store = createAppStore();
    const session: Session = {
      id: "s1", root_session_id: "s1", project_id: "p1", owner_person_id: "person",
      posture: "build", mode: "ask", started: true, status: "idle",
      created_at: "t", activity_at: "t", updated_at: "t",
    };
    store.actions.setCurrentSession(session);
    const client = stubClient({
      getSessionBootstrap: async () => bootstrap({ ...session, mode: "agent" }),
      getActiveWorkflowRun: async () => undefined,
      listSessionWorkflowRuns: async () => ({ runs: [] }),
      listWorkflows: async () => [],
    });
    await reconcileActiveScope(store, client, [], { resumeVisible: true });
    expect(store.state.currentSession).toMatchObject({ mode: "agent", started: true });
    expect(store.state.chatHydrationLock).toBeUndefined();
  });

  it("rejects delayed bootstrap chrome and transcript after an additional authority gate expires", async () => {
    const store = createAppStore();
    const session: Session = { mode: "agent" as const, started: true, root_session_id: "kept", id: "kept", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", workspace_path: "/project", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" };
    store.actions.setCurrentSession(session);
    let finish!: (value: SessionBootstrap) => void;
    let current = true;
    const client = stubClient({ getSessionBootstrap: () => new Promise(resolve => { finish = resolve; }) });
    const reading = reconcileActiveScope(store, client, [], { resumeVisible: true, shouldApply: () => current });
    current = false;
    const incoming: Message = { id: "old-message", role: "assistant", origin: "model", authority: "none", trust_tier: "trusted", content: "Old host reply", created_at: "t", seq: 1 };
    finish(bootstrap({ ...session, title: "Old host title" }, [incoming], 1));
    await reading;
    expect(store.state.currentSession?.title).not.toBe("Old host title");
    expect(store.state.messages).toEqual([]);
  });

  it("installs no transcript when authority expires while the workflow run is still loading", async () => {
    const store = createAppStore();
    const session: Session = { mode: "agent" as const, started: true, root_session_id: "kept", id: "kept", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", workspace_path: "/project", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" };
    store.actions.setCurrentSession(session);
    const incoming: Message = { id: "old-message", role: "assistant", origin: "model", authority: "none", trust_tier: "trusted", content: "Old host reply", created_at: "t", seq: 1 };
    let current = true;
    let finishRun!: () => void;
    const getActiveWorkflowRun = vi.fn(() => new Promise<undefined>((resolve) => { finishRun = () => resolve(undefined); }));
    const client = stubClient({
      getSessionBootstrap: async () => bootstrap(session, [incoming], 1),
      getActiveWorkflowRun,
      listSessionWorkflowRuns: async () => ({ runs: [] }),
      listWorkflows: async () => [], listBlueprints: async () => [],
    });
    const reading = reconcileActiveScope(store, client, [], { resumeVisible: true, shouldApply: () => current });
    await vi.waitFor(() => expect(getActiveWorkflowRun).toHaveBeenCalled());
    current = false;
    finishRun();
    await reading;
    expect(store.state.messages).toEqual([]);
  });

  it.each(["running_tool", "awaiting_wake", "preparing_context"] as const)(
    "replaces missed %s activity edges from the host snapshot without touching another chat",
    async (kind) => {
      const store = createAppStore();
      const session: Session = { mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", workspace_path: "/project", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" };
      store.actions.setCurrentSession(session);
      const lease: ActivityEvent = { activity_id: "old", session_id: session.id, kind, status: "active", role: "coordinator", seq: 1, epoch: "epoch-1", started_at: "2026-09-15T00:00:00Z" };
      store.actions.setActivity(lease);
      store.actions.setActivity({ ...lease, session_id: "other" });
      const snapshot = bootstrap(session);
      const client = stubClient({
        getSessionBootstrap: async () => snapshot,
        getActiveWorkflowRun: async () => undefined,
        listSessionWorkflowRuns: async () => ({ runs: [] }),
        listWorkflows: async () => [], listBlueprints: async () => [],
      });
      await reconcileActiveScope(store, client, [], { resumeVisible: true });
      expect(store.state.sessionActivity.s1?.activities).toBeUndefined();
      expect(store.state.sessionActivity.other?.activities?.old).toBeDefined();
      snapshot.activities = [{ ...lease, activity_id: "current" }];
      await reconcileActiveScope(store, client, [], { resumeVisible: true });
      expect(Object.keys(store.state.sessionActivity.s1?.activities ?? {})).toEqual(["current"]);
      // A real wake lease remains live across an idle session snapshot.
      expect(store.state.currentSession?.status).toBe("idle");
    },
  );

  it("does not clear a new session while missing-session cleanup awaits persistence", async () => {
    const store = createAppStore();
    const session: Session = { mode: "agent" as const, started: true, root_session_id: "a", id: "a", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", workspace_path: "/project", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" };
    store.actions.setCurrentSession(session);
    let entered!: () => void;
    let finish!: () => void;
    const started = new Promise<void>((resolve) => { entered = resolve; });
    const persistence = new Promise<void>((resolve) => { finish = resolve; });
    const old = reconcileActiveScope(store, stubClient({ getSessionBootstrap: async () => { throw new LycaonApiError("Missing", 404, "session_not_found"); } }), [], {
      onSessionGone: async () => { entered(); await persistence; },
      shouldApply: () => true,
    });
    await started;
    store.actions.setCurrentSession({ ...session, id: "b" });
    store.actions.installTranscriptBaseline("b", [{ id: "b-message", role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "Keep", created_at: "t", seq: 1 }], 1);
    finish();
    await old;
    expect(store.state.currentSession?.id).toBe("b");
    expect(store.state.messages.map((message) => message.id)).toEqual(["b-message"]);
  });

  it.each([true, false])("keeps the latest bootstrap when older finishes first: %s", async (olderFirst) => {
    const store = createAppStore();
    const session: Session = { mode: "agent" as const, started: true, root_session_id: "s1", id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", workspace_path: "/project", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t" };
    store.actions.setCurrentSession(session);
    let finishOld!: (value: SessionBootstrap) => void;
    let finishNew!: (value: SessionBootstrap) => void;
    const oldResponse = new Promise<SessionBootstrap>((resolve) => { finishOld = resolve; });
    const newResponse = new Promise<SessionBootstrap>((resolve) => { finishNew = resolve; });
    const clientFor = (response: Promise<SessionBootstrap>) => stubClient({
      getSessionBootstrap: () => response,
      getActiveWorkflowRun: async () => undefined,
      listSessionWorkflowRuns: async () => ({ runs: [] }),
      listWorkflows: async () => [],
      listBlueprints: async () => [],
    });
    const oldRead = reconcileActiveScope(store, clientFor(oldResponse), []);
    const newRead = reconcileActiveScope(store, clientFor(newResponse), []);
    if (olderFirst) {
      finishOld(bootstrap({ ...session, title: "Old" }));
      await oldRead;
      expect(store.state.currentSession?.title).toBeUndefined();
      finishNew(bootstrap({ ...session, title: "New" }));
    } else {
      finishNew(bootstrap({ ...session, title: "New" }));
      await newRead;
      finishOld(bootstrap({ ...session, title: "Old" }));
    }
    await Promise.all([oldRead, newRead]);
    expect(store.state.currentSession?.title).toBe("New");
  });

  it("discards a bootstrap after switching away and back to the same session", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "s1",
      id: "s1", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "p1", workspace_path: "/project", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    };
    store.actions.setCurrentSession(session);
    let finish!: (value: SessionBootstrap) => void;
    const response = new Promise<SessionBootstrap>((resolve) => { finish = resolve; });
    const old = reconcileActiveScope(store, stubClient({ getSessionBootstrap: () => response }), []);
    store.actions.setCurrentSession({ ...session, id: "s2" });
    store.actions.setCurrentSession({ ...session, title: "Reopened" });
    finish(bootstrap({ ...session, title: "Old" }));
    await old;
    expect(store.state.currentSession?.title).toBe("Reopened");
  });

  it("opens the transcript while the board is pending and reports enrichment failure independently", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "opening",
      id: "opening", owner_person_id: "00000000-0000-4000-8000-000000000002", project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p", posture: "build", status: "idle", created_at: "t", activity_at: "t", updated_at: "t",
    };
    store.actions.setCurrentSession(session);
    let rejectBoard!: (err: Error) => void;
    const board = new Promise<never>((_, reject) => { rejectBoard = reject; });
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => bootstrap(session, [
        { id: "opening-message", role: "user", origin: "user", authority: "user", trust_tier: "trusted", content: "hello", created_at: "t", seq: 1 },
      ], 1)),
      getBoard: vi.fn(() => board),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });
    await reconcileActiveScope(store, client, [wireProject("/tmp/p", session.project_id)], { resumeVisible: true });
    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.messages[0]?.content).toBe("hello");
    expect(store.state.boardLoad.state).toBe("loading");
    expect(client.getBoard).toHaveBeenCalledTimes(1);
    rejectBoard(new Error("Board unavailable"));
    await vi.waitFor(() => expect(store.state.boardLoad.state).toBe("error"));
    expect(store.state.currentSession?.id).toBe(session.id);
    expect(store.state.messages[0]?.content).toBe("hello");
  });

  it("refreshes session-scoped slices from the server", async () => {
    const store = createAppStore();
    const projects = createProjectsStore(() => null, {
      onProjectEvent: () => () => {},
    });
    projects.load([wireProject("/tmp/p")]);
    bindAppConnection(connectionServicesFixture({ projects: projects }));
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.setWorkers([
      {
        label: "implementer",
        id: "w-stale",
        parent_session_id: "sess-1",
        child_session_id: "child-stale",
        agent_type: "implementer",
        status: "complete",
        created_at: "t",
      },
    ]);
    store.actions.applyWorkerTranscriptRows("child-stale", [
      { id: "m1", role: "assistant", origin: "model" as const, authority: "none" as const, trust_tier: "trusted" as const, content: "old", created_at: "t" },
    ]);

    const ambientRun = {
      id: "run-1",
      session_id: "sess-1",
      workflow_id: "implement",
      workflow_version: "1.0.0",
      attach_policy: "session_create" as const,
      status: "running" as const,
      current_phase: "work",
      created_at: "t",
      updated_at: "t",
    };
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () =>
        bootstrap(
          {
            mode: "agent" as const,
            started: true,
            root_session_id: "sess-1",
            id: "sess-1",
            owner_person_id: "00000000-0000-4000-8000-000000000002",
            project_id: "00000000-0000-4000-8000-000000000001",
            workspace_path: "/tmp/p",
            posture: "build",
            status: "busy",
            created_at: "t",
            activity_at: "t",
            updated_at: "t2",
          },
          [
            {
              id: "m2",
              role: "user",
              origin: "user" as const,
              authority: "user" as const,
              trust_tier: "trusted" as const,
              content: "fresh",
              workflow_run_id: "run-1",
              created_at: "t2",
            },
          ],
        ),
      ),
      listWorkers: vi.fn(async () => []),
      getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
      getActiveWorkflowRun: vi.fn(async () => ambientRun),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [ambientRun] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    await reconcileActiveScope(store, client, emptyProjects);

    expect(store.state.currentSession?.status).toBe("busy");
    expect(store.state.messages).toHaveLength(1);
    expect(store.state.workers).toEqual([]);
    expect(store.state.workerTranscripts).toEqual({});
  });

  it("clears foreground when session was deleted server-side", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "gone",
      id: "gone",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    const gone = vi.fn();
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => {
        throw new LycaonApiError("missing", 404, "session_not_found");
      }),
    });

    await expect(
      reconcileActiveScope(store, client, emptyProjects, {
        onSessionGone: gone,
      }),
    ).rejects.toBeInstanceOf(LycaonApiError);
    expect(gone).toHaveBeenCalledWith({
      projectId: "00000000-0000-4000-8000-000000000001",
      sessionId: "gone",
    });
    expect(store.state.currentSession).toBeUndefined();
  });

  it("resumeVisible keeps the transcript mounted while reconciling", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.installTranscriptBaseline(
      "sess-1",
      [{ id: "m1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "cached", created_at: "t", seq: 1 }],
      1,
    );

    const ambientRun = {
      id: "run-1",
      session_id: "sess-1",
      workflow_id: "implement",
      workflow_version: "1.0.0",
      attach_policy: "session_create" as const,
      status: "running" as const,
      current_phase: "work",
      created_at: "t",
      updated_at: "t",
    };
    let resolveMessages!: () => void;
    const messagesGate = new Promise<void>((resolve) => {
      resolveMessages = resolve;
    });
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => {
        await messagesGate;
        return bootstrap(
          {
            mode: "agent" as const,
            started: true,
            root_session_id: "sess-1",
            id: "sess-1",
            owner_person_id: "00000000-0000-4000-8000-000000000002",
            project_id: "00000000-0000-4000-8000-000000000001",
            workspace_path: "/tmp/p",
            posture: "build",
            status: "idle",
            created_at: "t",
            activity_at: "t",
            updated_at: "t",
          },
          [
            { id: "m1", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "cached", created_at: "t", seq: 1 },
          ],
          1,
        );
      }),
      listWorkers: vi.fn(async () => []),
      getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
      getActiveWorkflowRun: vi.fn(async () => ambientRun),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [ambientRun] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const reconcile = reconcileActiveScope(store, client, emptyProjects, {
      resumeVisible: true,
    });
    expect(store.state.chatHydrationLock).toBe("sess-1");
    expect(store.state.messages).toHaveLength(1);
    resolveMessages();
    await reconcile;
    expect(store.state.chatHydrationLock).toBeUndefined();
  });

  it("drops stale resumeVisible writes after the foreground session changes", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-a",
      id: "sess-a",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.installTranscriptBaseline(
      "sess-a",
      [{ id: "m-a", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "a", created_at: "t", seq: 1 }],
      1,
    );

    let resolveMessages!: () => void;
    const messagesGate = new Promise<void>((resolve) => {
      resolveMessages = resolve;
    });
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => {
        await messagesGate;
        return bootstrap(
          {
            mode: "agent" as const,
            started: true,
            root_session_id: "sess-a",
            id: "sess-a",
            owner_person_id: "00000000-0000-4000-8000-000000000002",
            project_id: "00000000-0000-4000-8000-000000000001",
            workspace_path: "/tmp/p",
            posture: "build",
            status: "idle",
            created_at: "t",
            activity_at: "t",
            updated_at: "t",
          },
          [
            { id: "m-a", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "a", created_at: "t", seq: 1 },
          ],
          1,
        );
      }),
      listWorkers: vi.fn(async () => []),
      getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const stale = reconcileActiveScope(store, client, emptyProjects, {
      resumeVisible: true,
    });
    expect(store.state.chatHydrationLock).toBe("sess-a");

    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-b",
      id: "sess-b",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.beginSessionResumeSwitch("sess-b");
    store.actions.installTranscriptBaseline(
      "sess-b",
      [{ id: "m-b", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "b", created_at: "t", seq: 1 }],
      1,
    );
    store.actions.completeChatSessionHydration();

    resolveMessages();
    await stale;

    expect(store.state.currentSession?.id).toBe("sess-b");
    expect(store.state.messages[0]?.content).toBe("b");
    expect(store.state.chatHydrationLock).toBeUndefined();
  });

  it("skips reconnect reconcile while a different session controls the hydration lock", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-a",
      id: "sess-a",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.beginSessionResumeSwitch("sess-b");

    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => bootstrap(store.state.currentSession!)),
      listWorkers: vi.fn(async () => []),
      getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
    });

    await reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(client.getSessionBootstrap).not.toHaveBeenCalled();
    expect(store.state.chatHydrationLock).toBe("sess-b");
  });

  it("skips reconnect reconcile while a cross-project wildcard lock is held", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-a",
      id: "sess-a",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.clearChatForSessionSwitch("*");

    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => bootstrap(store.state.currentSession!)),
      listWorkers: vi.fn(async () => []),
      getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
    });

    await reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(client.getSessionBootstrap).not.toHaveBeenCalled();
    expect(store.state.chatHydrationLock).toBe("*");
  });

  it("switch-held hydrate may proceed under a wildcard lock", async () => {
    const store = createAppStore();
    store.actions.clearChatForSessionSwitch("*");
    // The switch rebinds currentSession before reconciliation.
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-b",
      id: "sess-b",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });

    const ambientRun = {
      id: "run-1",
      session_id: "sess-b",
      workflow_id: "implement",
      workflow_version: "1.0.0",
      attach_policy: "session_create" as const,
      status: "running" as const,
      current_phase: "work",
      created_at: "t",
      updated_at: "t",
    };
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => bootstrap(store.state.currentSession!)),
      listWorkers: vi.fn(async () => []),
      getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
      getActiveWorkflowRun: vi.fn(async () => ambientRun),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [ambientRun] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    await reconcileActiveScope(store, client, emptyProjects, {
      resumeVisible: true,
      fromSessionSwitch: true,
    });
    expect(client.getSessionBootstrap).toHaveBeenCalled();
    expect(store.state.chatHydrationLock).toBeUndefined();
  });

  it("resumeVisible skips beginSessionResumeSwitch when the lock already matches", async () => {
    const store = createAppStore();
    store.actions.setCurrentSession({
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-1",
      id: "sess-1",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "00000000-0000-4000-8000-000000000001",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.beginSessionResumeSwitch("sess-1");
    store.actions.setPendingCheckpoints("sess-1", store.state.sessionViewEpoch, store.state.checkpointEventEpoch, [
      {
        checkpointId: "cp-1",
        sessionId: "sess-1",
        kind: "tool_approval",
        status: "pending",
      },
    ]);

    const ambientRun = {
      id: "run-1",
      session_id: "sess-1",
      workflow_id: "implement",
      workflow_version: "1.0.0",
      attach_policy: "session_create" as const,
      status: "running" as const,
      current_phase: "work",
      created_at: "t",
      updated_at: "t",
    };
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => ({
        ...bootstrap(store.state.currentSession!),
        checkpoints: [
          {
            id: "cp-1",
            session_id: "sess-1",
            kind: "tool_approval" as const,
            status: "pending" as const,
            issued_at: "t",
          },
        ],
      })),
      listWorkers: vi.fn(async () => []),
      getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
      getActiveWorkflowRun: vi.fn(async () => ambientRun),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [ambientRun] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    await reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(store.state.pendingCheckpoints).toHaveLength(1);
  });

  it("applies transcript, resumes events, and reports when auxiliary chrome throws after installSessionBootstrap", async () => {
    const store = createAppStore();
    const services = connectionServicesFixture({ app: store });
    const { dispose } = bindAppConnection(services);
    try {
      const session: Session = {
        mode: "agent" as const,
        started: true,
        root_session_id: "sess-chrome-err",
        id: "sess-chrome-err",
        owner_person_id: "00000000-0000-4000-8000-000000000002",
        project_id: "proj-1",
        workspace_path: "/tmp/p",
        posture: "build",
        status: "idle",
        created_at: "t",
        activity_at: "t",
        updated_at: "t",
      };
      store.actions.setCurrentSession(session);
      store.actions.beginSessionResumeSwitch(session.id);

      const snap: SessionBootstrap = {
        ...bootstrap(
          session,
          [
            {
              id: "m-fresh",
              role: "user",
              origin: "user",
              authority: "user",
              trust_tier: "trusted",
              content: "latest question",
              created_at: "t",
              seq: 2,
            },
          ],
          2,
        ),
        event_cursor: "cursor-42",
      };
      Object.defineProperty(snap, "background_outputs", {
        get() {
          throw new Error("auxiliary background failure");
        },
      });

      const client = stubClient({
        getSessionBootstrap: vi.fn(async () => snap),
        listWorkers: vi.fn(async () => []),
        getBoard: vi.fn(async () => ({ tasks: [], updated_at: "t" })),
        getActiveWorkflowRun: vi.fn(async () => undefined),
        listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
        listWorkflows: vi.fn(async () => []),
        listBlueprints: vi.fn(async () => []),
      });

      const cursor = await reconcileActiveScope(store, client, emptyProjects, {
        resumeVisible: true,
        fromSessionSwitch: true,
      });

      expect(cursor).toBe("cursor-42");
      expect(store.state.messages.map((m) => m.id)).toEqual(["m-fresh"]);
      expect(store.state.chatHydrationLock).toBeUndefined();
      expect([...services.notices.index().values()].flat()).toHaveLength(1);
    } finally {
      dispose();
    }
  });

  it("surfaces transcript hydration errors after installSessionBootstrap instead of treating the epoch bump as supersession", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-post-epoch-err",
      id: "sess-post-epoch-err",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    store.actions.setCurrentSession(session);
    store.actions.beginSessionResumeSwitch(session.id);

    const snap = bootstrap(
      session,
      [
        {
          id: "m-missing-run",
          role: "user",
          origin: "user",
          authority: "user",
          trust_tier: "trusted",
          content: "needs run",
          workflow_run_id: "run-boom",
          created_at: "t",
          seq: 1,
        },
      ],
      1,
    );
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => snap),
      getActiveWorkflowRun: vi.fn(async () => {
        throw new Error("workflow lookup failed");
      }),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    await expect(
      reconcileActiveScope(store, client, emptyProjects, {
        resumeVisible: true,
        fromSessionSwitch: true,
      }),
    ).rejects.toThrow("workflow lookup failed");
    expect(store.state.chatHydrationLock).toBeUndefined();
  });

  it("replays two buffered live events once in order before later live events on ordinary bootstrap failure and preserves original error", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-replay-err",
      id: "sess-replay-err",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    const m1: Message = {
      id: "m1", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "baseline", seq: 1, ord: 1, created_at: "t",
    };
    const m2: Message = {
      id: "m2", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-live-1", seq: 2, ord: 2, created_at: "t",
    };
    const m3: Message = {
      id: "m3", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-live-2", seq: 3, ord: 3, created_at: "t",
    };
    const m4: Message = {
      id: "m4", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "after-failure", seq: 4, ord: 4, created_at: "t",
    };
    store.actions.setCurrentSession(session);
    store.actions.installTranscriptBaseline(session.id, [m1], 1);

    let rejectBootstrap!: (err: Error) => void;
    const client = stubClient({
      getSessionBootstrap: () => new Promise<SessionBootstrap>((_res, rej) => { rejectBootstrap = rej; }),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const upsertSpy = vi.spyOn(store.actions, "upsertMessage");
    const pending = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(store.state.chatHydrationLock).toBe(session.id);

    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m2 })).toBe(false);
    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m3 })).toBe(false);
    expect(store.state.chatHydrationBuffer.map((e) => e.message.id)).toEqual(["m2", "m3"]);

    const boom = new Error("transient 502");
    rejectBootstrap(boom);
    await expect(pending).rejects.toBe(boom);

    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.chatHydrationBuffer).toEqual([]);
    expect(store.state.messages.map((m) => [m.id, m.content])).toEqual([
      ["m1", "baseline"],
      ["m2", "buffered-live-1"],
      ["m3", "buffered-live-2"],
    ]);
    expect(upsertSpy.mock.calls.map(([msg]) => msg.id)).toEqual(["m2", "m3"]);

    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m4 })).toBe(true);
    expect(store.state.messages.map((m) => [m.id, m.content])).toEqual([
      ["m1", "baseline"],
      ["m2", "buffered-live-1"],
      ["m3", "buffered-live-2"],
      ["m4", "after-failure"],
    ]);
  });

  it("replays two buffered live events once in order on mid-hydrate workflow-fetch failure and preserves original error", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-wf-replay-err",
      id: "sess-wf-replay-err",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    const m1: Message = {
      id: "m1", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "baseline", seq: 1, ord: 1, created_at: "t",
    };
    const m2: Message = {
      id: "m2", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-during-wf-1", seq: 2, ord: 2, created_at: "t",
    };
    const m3: Message = {
      id: "m3", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-during-wf-2", seq: 3, ord: 3, created_at: "t",
    };
    const m4: Message = {
      id: "m4", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "after-wf-failure", seq: 4, ord: 4, created_at: "t",
    };
    store.actions.setCurrentSession(session);
    store.actions.installTranscriptBaseline(session.id, [m1], 1);

    let workflowStarted!: () => void;
    const workflowEntered = new Promise<void>((resolve) => { workflowStarted = resolve; });
    let rejectWorkflow!: (err: Error) => void;
    const client = stubClient({
      getSessionBootstrap: vi.fn(async () => bootstrap(session, [m1], 1)),
      getActiveWorkflowRun: () => {
        workflowStarted();
        return new Promise<undefined>((_res, rej) => { rejectWorkflow = rej; });
      },
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const upsertSpy = vi.spyOn(store.actions, "upsertMessage");
    const pending = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    await workflowEntered;
    expect(store.state.chatHydrationLock).toBe(session.id);

    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m2 })).toBe(false);
    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m3 })).toBe(false);
    expect(store.state.chatHydrationBuffer.map((e) => e.message.id)).toEqual(["m2", "m3"]);

    const boom = new Error("workflow 500");
    rejectWorkflow(boom);
    await expect(pending).rejects.toBe(boom);

    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.chatHydrationBuffer).toEqual([]);
    expect(store.state.messages.map((m) => [m.id, m.content])).toEqual([
      ["m1", "baseline"],
      ["m2", "buffered-during-wf-1"],
      ["m3", "buffered-during-wf-2"],
    ]);
    expect(upsertSpy.mock.calls.map(([msg]) => msg.id)).toEqual(["m2", "m3"]);

    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m4 })).toBe(true);
    expect(store.state.messages.map((m) => [m.id, m.content])).toEqual([
      ["m1", "baseline"],
      ["m2", "buffered-during-wf-1"],
      ["m3", "buffered-during-wf-2"],
      ["m4", "after-wf-failure"],
    ]);
  });

  it("keeps session-gone reset semantics without replaying buffered events on SessionNotFound", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-gone-buf",
      id: "sess-gone-buf",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    const m2: Message = {
      id: "m2", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-before-404", seq: 2, ord: 2, created_at: "t",
    };
    store.actions.setCurrentSession(session);

    let rejectBootstrap!: (err: unknown) => void;
    const onSessionGone = vi.fn(async () => {});
    const client = stubClient({
      getSessionBootstrap: () => new Promise<SessionBootstrap>((_res, rej) => { rejectBootstrap = rej; }),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const pending = reconcileActiveScope(store, client, emptyProjects, {
      resumeVisible: true,
      onSessionGone,
    });
    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m2 })).toBe(false);

    rejectBootstrap(new LycaonApiError("not found", 404, "session_not_found"));
    await expect(pending).rejects.toThrow("not found");

    expect(onSessionGone).toHaveBeenCalledWith({ projectId: "proj-1", sessionId: session.id });
    expect(store.state.currentSession).toBeUndefined();
    expect(store.state.messages).toEqual([]);
    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.chatHydrationBuffer).toEqual([]);
  });

  it("ignores late failure from a superseded request without double replay or stale install", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-superseded",
      id: "sess-superseded",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    const m1: Message = {
      id: "m1", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "baseline", seq: 1, ord: 1, created_at: "t",
    };
    const m2: Message = {
      id: "m2", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "live-buffered", seq: 2, ord: 2, created_at: "t",
    };
    store.actions.setCurrentSession(session);
    store.actions.installTranscriptBaseline(session.id, [m1], 1);

    let rejectFirst!: (err: Error) => void;
    let resolveSecond!: (snap: SessionBootstrap) => void;
    let calls = 0;
    const client = stubClient({
      getSessionBootstrap: () => new Promise<SessionBootstrap>((res, rej) => {
        if (++calls === 1) rejectFirst = rej;
        else resolveSecond = res;
      }),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const upsertSpy = vi.spyOn(store.actions, "upsertMessage");
    const first = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m2 })).toBe(false);

    // Second request supersedes the first and completes normally.
    const second = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    resolveSecond(bootstrap(session, [m1], 1));
    await second;
    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.messages.map((m) => m.id)).toEqual(["m1", "m2"]);
    expect(upsertSpy.mock.calls.filter(([msg]) => msg.id === "m2")).toHaveLength(1);

    // Late error from the superseded first request is ignored without double replay.
    rejectFirst(new Error("late failure"));
    await expect(first).resolves.toBeUndefined();
    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.messages.map((m) => m.id)).toEqual(["m1", "m2"]);
    expect(upsertSpy.mock.calls.filter(([msg]) => msg.id === "m2")).toHaveLength(1);
  });

  it("retains hydration lock and buffered events for a pending same-session second request when the first fails", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-superseded-pending",
      id: "sess-superseded-pending",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    const m1: Message = {
      id: "m1", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "baseline", seq: 1, ord: 1, created_at: "t",
    };
    const m2: Message = {
      id: "m2", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-1", seq: 2, ord: 2, created_at: "t",
    };
    const m3: Message = {
      id: "m3", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-2", seq: 3, ord: 3, created_at: "t",
    };
    store.actions.setCurrentSession(session);
    store.actions.installTranscriptBaseline(session.id, [m1], 1);

    let rejectFirst!: (err: Error) => void;
    let resolveSecond!: (snap: SessionBootstrap) => void;
    let calls = 0;
    const client = stubClient({
      getSessionBootstrap: () => new Promise<SessionBootstrap>((res, rej) => {
        if (++calls === 1) rejectFirst = rej;
        else resolveSecond = res;
      }),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const upsertSpy = vi.spyOn(store.actions, "upsertMessage");
    const first = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    const epochAfterFirst = store.state.sessionViewEpoch;
    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m2 })).toBe(false);
    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m3 })).toBe(false);

    // Same-session second request reuses the matching lock and epoch while still pending.
    const second = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(store.state.sessionViewEpoch).toBe(epochAfterFirst);
    expect(store.state.chatHydrationLock).toBe(session.id);

    // First request fails before second installs chrome; second must retain lock and buffer.
    rejectFirst(new Error("superseded bootstrap failure"));
    await expect(first).resolves.toBeUndefined();
    expect(store.state.chatHydrationLock).toBe(session.id);
    expect(store.state.chatHydrationBuffer.map((e) => e.message.id)).toEqual(["m2", "m3"]);
    expect(store.state.messages.map((m) => m.id)).toEqual(["m1"]);
    expect(upsertSpy).not.toHaveBeenCalled();

    // Second request completes and drains the retained buffer once in order.
    resolveSecond(bootstrap(session, [m1], 1));
    await second;
    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.chatHydrationBuffer).toEqual([]);
    expect(store.state.messages.map((m) => [m.id, m.content])).toEqual([
      ["m1", "baseline"],
      ["m2", "buffered-1"],
      ["m3", "buffered-2"],
    ]);
    expect(upsertSpy.mock.calls.map(([msg]) => msg.id)).toEqual(["m2", "m3"]);
  });

  it("retains lock and buffer for a pending same-session second request when first workflow fetch fails", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-superseded-wf-pending",
      id: "sess-superseded-wf-pending",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    const m1: Message = {
      id: "m1", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "baseline", seq: 1, ord: 1, created_at: "t",
    };
    const m2: Message = {
      id: "m2", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-wf-1", seq: 2, ord: 2, created_at: "t",
    };
    const m3: Message = {
      id: "m3", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "buffered-wf-2", seq: 3, ord: 3, created_at: "t",
    };
    store.actions.setCurrentSession(session);
    store.actions.installTranscriptBaseline(session.id, [m1], 1);

    let firstWorkflowStarted!: () => void;
    const firstWorkflowEntered = new Promise<void>((resolve) => { firstWorkflowStarted = resolve; });
    let rejectFirstWorkflow!: (err: Error) => void;
    let resolveSecondBootstrap!: (snap: SessionBootstrap) => void;
    let bootstrapCalls = 0;
    let workflowCalls = 0;
    const client = stubClient({
      getSessionBootstrap: () => {
        if (++bootstrapCalls === 1) return Promise.resolve(bootstrap(session, [m1], 1));
        return new Promise<SessionBootstrap>((res) => { resolveSecondBootstrap = res; });
      },
      getActiveWorkflowRun: () => {
        if (++workflowCalls === 1) {
          firstWorkflowStarted();
          return new Promise<undefined>((_res, rej) => { rejectFirstWorkflow = rej; });
        }
        return Promise.resolve(undefined);
      },
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const upsertSpy = vi.spyOn(store.actions, "upsertMessage");
    const first = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    await firstWorkflowEntered;

    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m2 })).toBe(false);
    expect(applyMessageEvent(store, { session_id: session.id, op: "append", message: m3 })).toBe(false);

    // Start second same-session reconcile while first is stalled in workflow fetch.
    const second = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(store.state.chatHydrationLock).toBe(session.id);

    // Reject first workflow fetch before second bootstrap resolves; second retains lock and buffer.
    rejectFirstWorkflow(new Error("superseded workflow failure"));
    await expect(first).resolves.toBeUndefined();
    expect(store.state.chatHydrationLock).toBe(session.id);
    expect(store.state.chatHydrationBuffer.map((e) => e.message.id)).toEqual(["m2", "m3"]);
    expect(store.state.messages.map((m) => m.id)).toEqual(["m1"]);
    expect(upsertSpy).not.toHaveBeenCalled();

    // Second request completes and drains the retained buffer once in order.
    resolveSecondBootstrap(bootstrap(session, [m1], 1));
    await second;
    expect(store.state.chatHydrationLock).toBeUndefined();
    expect(store.state.chatHydrationBuffer).toEqual([]);
    expect(store.state.messages.map((m) => [m.id, m.content])).toEqual([
      ["m1", "baseline"],
      ["m2", "buffered-wf-1"],
      ["m3", "buffered-wf-2"],
    ]);
    expect(upsertSpy.mock.calls.map(([msg]) => msg.id)).toEqual(["m2", "m3"]);
  });

  it("ignores late failure after a foreign session switch or expired shouldApply without replaying stale events", async () => {
    const store = createAppStore();
    const s1: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-a",
      id: "sess-a",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    const s2: Session = { ...s1, id: "sess-b", root_session_id: "sess-b" };
    const m2: Message = {
      id: "m2", role: "assistant", origin: "model", authority: "system",
      trust_tier: "trusted", content: "stale-a-event", seq: 2, ord: 2, created_at: "t",
    };
    store.actions.setCurrentSession(s1);

    let rejectForeign!: (err: Error) => void;
    const client = stubClient({
      getSessionBootstrap: () => new Promise<SessionBootstrap>((_res, rej) => { rejectForeign = rej; }),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const foreignReq = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    expect(applyMessageEvent(store, { session_id: s1.id, op: "append", message: m2 })).toBe(false);

    // Switch to foreign session s2.
    store.actions.setCurrentSession(s2);
    store.actions.beginSessionResumeSwitch(s2.id);
    expect(store.state.chatHydrationLock).toBe(s2.id);

    rejectForeign(new Error("late foreign error"));
    await expect(foreignReq).resolves.toBeUndefined();
    expect(store.state.currentSession?.id).toBe(s2.id);
    expect(store.state.chatHydrationLock).toBe(s2.id);
    expect(store.state.messages).toEqual([]);

    // Also cover expired shouldApply on an active session whose lock is still held.
    let allowed = true;
    let rejectExpired!: (err: Error) => void;
    const client2 = stubClient({
      getSessionBootstrap: () => new Promise<SessionBootstrap>((_res, rej) => { rejectExpired = rej; }),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });
    const expiredReq = reconcileActiveScope(store, client2, emptyProjects, {
      resumeVisible: true,
      shouldApply: () => allowed,
    });
    allowed = false;
    rejectExpired(new Error("late expired error"));
    await expect(expiredReq).resolves.toBeUndefined();
    expect(store.state.chatHydrationLock).toBe(s2.id);
  });

  it("does not replay when hydration lock was already cleared before failure", async () => {
    const store = createAppStore();
    const session: Session = {
      mode: "agent" as const,
      started: true,
      root_session_id: "sess-no-lock",
      id: "sess-no-lock",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "proj-1",
      workspace_path: "/tmp/p",
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    };
    store.actions.setCurrentSession(session);

    let rejectBootstrap!: (err: Error) => void;
    const client = stubClient({
      getSessionBootstrap: () => new Promise<SessionBootstrap>((_res, rej) => { rejectBootstrap = rej; }),
      getActiveWorkflowRun: vi.fn(async () => undefined),
      listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
      listWorkflows: vi.fn(async () => []),
      listBlueprints: vi.fn(async () => []),
    });

    const takeSpy = vi.spyOn(store.actions, "takeHydrationBuffer");
    const pending = reconcileActiveScope(store, client, emptyProjects, { resumeVisible: true });
    // Simulate lock already completed externally while epoch/session/request still match.
    store.actions.completeChatSessionHydration();
    expect(store.state.chatHydrationLock).toBeUndefined();

    rejectBootstrap(new Error("after unlock"));
    await expect(pending).rejects.toThrow("after unlock");
    expect(takeSpy).not.toHaveBeenCalled();
  });
});
