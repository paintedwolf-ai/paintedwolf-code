import { render, screen, waitFor } from "@solidjs/testing-library";
import { flush, Show } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { createAppStore } from "../store/app-state.ts";
import { createProjectSessionsStore } from "../store/project-sessions-store.ts";
import { createProjectsStore } from "../store/projects-store.ts";
import { createRecentsStore } from "../store/recents-store.ts";
import { createShellStore } from "../store/shell-store.ts";
import { stubClient } from "../test/client-fixture.ts";
import { deriveStageScope } from "./stage-scope.ts";
import { ProjectLoadingStage } from "../components/shell/ProjectLoadingStage.tsx";
import { WorkspaceOpeningVeil } from "../components/shell/WorkspaceOpeningVeil.tsx";
import {
  createShellWorkspacePresentation,
  createWorkspaceIdentity,
} from "../components/shell/shell-workspace-presentation.ts";
import type { Project, ProjectEvent, Session } from "../api/types.ts";

vi.mock("../contributions/contribution-store.ts", async (original) => ({
  ...(await original<typeof import("../contributions/contribution-store.ts")>()),
  contributionFrameReady: () => true,
}));

type StageGateProps = {
  shell: ReturnType<typeof createShellStore>;
  appStore: ReturnType<typeof createAppStore>;
  projects?: ReturnType<typeof createProjectsStore>;
  recents?: ReturnType<typeof createRecentsStore>;
  projectSessions?: ReturnType<typeof createProjectSessionsStore>;
};

function StageGate(props: StageGateProps) {
  const projects =
    props.projects ??
    createProjectsStore(() => null, {
      onProjectEvent: () => () => undefined,
    });
  const recents = props.recents ?? createRecentsStore();
  const projectSessions =
    props.projectSessions ??
    createProjectSessionsStore(
      () => stubClient({ listProjectSessions: async () => ({ sessions: [], total: 0 }) }),
      { onSessionEvent: () => () => undefined },
    );

  const { stageScope, readyChat } = createWorkspaceIdentity({
    shell: props.shell,
    appStore: props.appStore,
    projects,
  });
  const presentation = createShellWorkspacePresentation({
    shell: props.shell,
    appStore: props.appStore,
    projects,
    recents,
    projectSessions,
    stageScope,
    nav: () => "projects",
  });

  return (
    <div
      data-testid="stage-gate"
      data-workspace-phase={stageScope().phase}
      data-workspace-revealed={String(presentation.workspaceRevealed())}
      data-veil-key={presentation.workspaceVeilKey() ?? ""}
    >
      <Show when={presentation.showHome()}>
        <div data-testid="home-view" />
      </Show>
      <Show when={readyChat()}>
        <div
          data-testid="chat-view"
          data-project-id={readyChat()?.projectId ?? ""}
          data-session-id={readyChat()?.sessionId ?? ""}
        />
      </Show>
      <Show when={presentation.workspaceVeilKey()} keyed>
        <WorkspaceOpeningVeil visible={!presentation.workspaceRevealed()}>
          <ProjectLoadingStage
            label={presentation.workspaceVeilLabel()}
            hint={presentation.workspaceVeilNotice()?.message}
            tone={presentation.workspaceVeilNotice()?.tone}
          />
        </WorkspaceOpeningVeil>
      </Show>
    </div>
  );
}

describe("shell stage scope across a cross-project launch", () => {
  it("does not mount ChatView with stale project while intent leads foreground", () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();

    shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });
    appStore.actions.setCurrentSession({
      id: "sess-a",
      project_id: "proj-a",
      status: "idle",
    } as Session);
    appStore.actions.installTranscriptBaseline(
      "sess-a",
      [{ id: "stale", role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const, content: "wrong repo", created_at: "t" }],
      0,
    );

    shell.beginStageSwitch({ projectId: "proj-b", kind: "same-project" });

    const scope = deriveStageScope(shell.state, appStore.state);
    expect(scope.phase).toBe("switching");
    expect(scope.project_id).toBe("proj-b");
    expect(scope.session_id).toBeNull();

    render(() => <StageGate shell={shell} appStore={appStore} />);
    expect(screen.getByTestId("stage-gate").getAttribute("data-workspace-phase")).toBe("switching");
    expect(screen.getByTestId("stage-gate").getAttribute("data-veil-key")).toBe("project:proj-b");
    expect(screen.getByTestId("shell-workspace-veil").hasAttribute("aria-hidden")).toBe(false);
    expect(screen.getByTestId("project-loading-stage")).toBeTruthy();
    expect(screen.queryByTestId("chat-view")).toBeNull();
    expect(screen.queryByTestId("home-view")).toBeNull();
  });

  it("shows loading stage during cross-project wildcard hydration lock", () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();

    shell.beginStageSwitch({ projectId: "proj-b", kind: "cross-project" });
    shell.commitStageScope({ projectId: "proj-b", sessionId: "sess-b" });
    appStore.actions.clearChatForSessionSwitch("*");

    const scope = deriveStageScope(shell.state, appStore.state);
    expect(scope.phase).toBe("switching");

    render(() => <StageGate shell={shell} appStore={appStore} />);
    expect(screen.getByTestId("stage-gate").getAttribute("data-workspace-phase")).toBe("switching");
    expect(screen.getByTestId("shell-workspace-veil").hasAttribute("aria-hidden")).toBe(false);
    expect(screen.getByTestId("project-loading-stage")).toBeTruthy();
    expect(screen.queryByTestId("chat-view")).toBeNull();
    expect(screen.queryByTestId("home-view")).toBeNull();
  });

  it("never paints Home between the outgoing project and a project being created", async () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();
    let projectEvent: ((ev: ProjectEvent) => void) | undefined;
    const projects = createProjectsStore(() => null, {
      onProjectEvent: (cb) => {
        projectEvent = cb;
        return () => undefined;
      },
    });
    const recents = createRecentsStore();
    projects.load([]);
    await recents.load();
    const client = stubClient({ listProjectSessions: async () => ({ sessions: [], total: 0 }) });
    const projectSessions = createProjectSessionsStore(() => client, {
      onSessionEvent: () => () => undefined,
    });
    projectSessions.setProject("proj-a");

    shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });
    appStore.actions.setCurrentSession({
      id: "sess-a",
      project_id: "proj-a",
      status: "idle",
    } as Session);
    render(() => (
      <StageGate
        shell={shell}
        appStore={appStore}
        projects={projects}
        recents={recents}
        projectSessions={projectSessions}
      />
    ));
    expect(screen.getByTestId("chat-view")).toBeTruthy();
    await waitFor(() =>
      expect(screen.getByTestId("shell-workspace-veil").getAttribute("aria-hidden")).toBe("true"),
    );

    // The user asked for a new project: the veil is up before any request.
    appStore.actions.clearChatForSessionSwitch("*");
    const token = shell.beginWorkspaceOpening({ label: "Untitled" });
    flush();
    expect(deriveStageScope(shell.state, appStore.state).phase).toBe("opening");
    expect(screen.getByTestId("stage-gate").getAttribute("data-workspace-phase")).toBe("opening");
    expect(screen.getByTestId("stage-gate").getAttribute("data-veil-key")).toBe(`opening:${token}`);
    expect(screen.getByTestId("shell-workspace-veil").hasAttribute("aria-hidden")).toBe(false);
    expect(screen.getByTestId("project-loading-stage")).toBeTruthy();
    expect(screen.queryByTestId("home-view")).toBeNull();
    expect(screen.queryByTestId("chat-view")).toBeNull();

    // The sidecar announces the record before the create response resolves.
    projectEvent?.({
      id: "proj-new",
      action: "created",
      project: {
        id: "proj-new",
        name: "",
        roots: [],
        is_draft: true,
      } as unknown as Project,
    });
    expect(projects.byId("proj-new")).toBeTruthy();
    expect(screen.queryByTestId("home-view")).toBeNull();
    expect(screen.getByTestId("shell-workspace-veil").hasAttribute("aria-hidden")).toBe(false);
    expect(screen.getByTestId("project-loading-stage")).toBeTruthy();

    // The response lands; the switch proper replaces the opening.
    shell.beginStageSwitch({ projectId: "proj-new", kind: "cross-project" });
    flush();
    expect(shell.state.opening).toBeNull();
    expect(deriveStageScope(shell.state, appStore.state).phase).toBe("switching");
    expect(screen.getByTestId("stage-gate").getAttribute("data-workspace-phase")).toBe("switching");
    expect(screen.getByTestId("stage-gate").getAttribute("data-veil-key")).toBe("project:proj-new");
    expect(screen.getByTestId("shell-workspace-veil").hasAttribute("aria-hidden")).toBe(false);
    expect(screen.getByTestId("project-loading-stage")).toBeTruthy();
    expect(screen.queryByTestId("home-view")).toBeNull();

    // A stale abandon from the superseded open changes nothing.
    shell.abandonWorkspaceOpening(token);
    flush();
    expect(shell.state.activeProjectId).toBe("proj-new");
    expect(screen.getByTestId("stage-gate").getAttribute("data-workspace-phase")).toBe("switching");
    expect(screen.queryByTestId("home-view")).toBeNull();
  });

  it("returns an abandoned open to Home", () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();
    render(() => <StageGate shell={shell} appStore={appStore} />);
    expect(screen.getByTestId("home-view")).toBeTruthy();
    expect(screen.queryByTestId("shell-workspace-veil")).toBeNull();

    const token = shell.beginWorkspaceOpening({ label: "widgets" });
    flush();
    expect(screen.queryByTestId("home-view")).toBeNull();
    expect(screen.getByTestId("stage-gate").getAttribute("data-veil-key")).toBe(`opening:${token}`);
    expect(screen.getByTestId("shell-workspace-veil").hasAttribute("aria-hidden")).toBe(false);
    expect(screen.getByTestId("project-loading-stage")).toBeTruthy();

    shell.abandonWorkspaceOpening(token);
    flush();
    expect(deriveStageScope(shell.state, appStore.state).phase).toBe("home");
    expect(screen.getByTestId("stage-gate").getAttribute("data-workspace-phase")).toBe("home");
    expect(screen.getByTestId("stage-gate").getAttribute("data-veil-key")).toBe("");
    expect(screen.getByTestId("home-view")).toBeTruthy();
    expect(screen.queryByTestId("shell-workspace-veil")).toBeNull();
    expect(screen.queryByTestId("project-loading-stage")).toBeNull();
  });

  it("mounts ChatView only when scope is ready and coherent", async () => {
    const shell = createShellStore("connected");
    const appStore = createAppStore();
    const projects = createProjectsStore(() => null, {
      onProjectEvent: () => () => undefined,
    });
    const recents = createRecentsStore();
    projects.load([]);
    await recents.load();
    const client = stubClient({ listProjectSessions: async () => ({ sessions: [], total: 0 }) });
    const projectSessions = createProjectSessionsStore(() => client, {
      onSessionEvent: () => () => undefined,
    });
    projectSessions.setProject("proj-a");

    shell.commitStageScope({ projectId: "proj-a", sessionId: "sess-a" });
    appStore.actions.setCurrentSession({
      id: "sess-a",
      project_id: "proj-a",
      status: "idle",
    } as Session);

    const scope = deriveStageScope(shell.state, appStore.state);
    expect(scope.phase).toBe("ready");

    render(() => (
      <StageGate
        shell={shell}
        appStore={appStore}
        projects={projects}
        recents={recents}
        projectSessions={projectSessions}
      />
    ));
    const chat = screen.getByTestId("chat-view");
    expect(chat.getAttribute("data-project-id")).toBe("proj-a");
    expect(chat.getAttribute("data-session-id")).toBe("sess-a");
    expect(screen.queryByTestId("home-view")).toBeNull();
    await waitFor(() =>
      expect(screen.getByTestId("shell-workspace-veil").getAttribute("aria-hidden")).toBe("true"),
    );
    expect(screen.getByTestId("stage-gate").getAttribute("data-workspace-revealed")).toBe("true");
  });
});
