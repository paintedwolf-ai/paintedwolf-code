import { completeChatHydrationAndReplay } from "../../chat/transcript/projection/message-events.ts";
import { render, screen, waitFor } from "@solidjs/testing-library";
import { createRoot, flush, Show } from "solid-js";
import { expect, it, vi } from "vitest";
import { createAppStore } from "../../store/app-state.ts";
import { createProjectSessionsStore } from "../../store/project-sessions-store.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
import { workspacePreparation } from "../../shell/workspace-preparation.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { StageSplitHost } from "./StageSplitHost.tsx";
import { WorkspaceOpeningVeil } from "./WorkspaceOpeningVeil.tsx";
import { createShellWorkspacePresentation, createWorkspaceIdentity } from "./shell-workspace-presentation.ts";

vi.mock("./AppMenuButton.tsx", () => ({ AppMenuButton: () => null }));
vi.mock("../../contributions/contribution-store.ts", async (original) => ({
  ...(await original<typeof import("../../contributions/contribution-store.ts")>()),
  contributionFrameReady: () => true,
}));

it("holds the allocated split until the next workspace's preparation and paint have completed", async () => {
  const appStore = createAppStore();
  const shell = createShellStore("connected");
  const projects = createProjectsStore(() => null, { onProjectEvent: () => () => undefined });
  const recents = createRecentsStore();
  projects.load([]);
  await recents.load();
  const client = stubClient({ listProjectSessions: async () => ({ sessions: [], total: 0 }) });
  const projectSessions = createProjectSessionsStore(() => client, { onSessionEvent: () => () => undefined });
  const first = "workspace-presentation-first";
  const second = "workspace-presentation-second";
  const switchTo = (projectId: string) => {
    shell.beginStageSwitch({ projectId, kind: "cross-project" });
    projectSessions.setProject(projectId);
  };
  switchTo(first);

  const Workspace = () => {
    const { stageScope } = createWorkspaceIdentity({ appStore, shell, projects });
    const presentation = createShellWorkspacePresentation({
      appStore, shell, projects, recents, projectSessions, stageScope, nav: () => "projects",
    });
    return (
      <StageSplitHost
        splitLive
        stageColumnOccupied={presentation.workspaceMounted()}
        chatColumnOccupied={presentation.workspaceMounted()}
        stageOnLeft
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={() => undefined}
        onChatEnter={() => undefined}
        stageColumn={
          <WorkspaceOpeningVeil visible={!presentation.workspaceRevealed()}>
            <span data-testid="opening-workspace">{presentation.workspaceVeilKey()}</span>
            <span data-testid="blocking-workspace">{presentation.workspacePending().join(",")}</span>
          </WorkspaceOpeningVeil>
        }
        chatColumn={<input data-testid="resident-chat" />}
        divider={null}
        drawer={
          <Show when={presentation.sidebarChatsPublished()}>
            <span data-testid="published-chat-list">{projectSessions.state.projectId}</span>
          </Show>
        }
        drawerEdges={[]}
      />
    );
  };
  render(() => <Workspace />);
  await waitFor(() => expect(screen.getByTestId("published-chat-list").textContent).toBe(first));
  expect(screen.getByTestId("shell-workspace-veil").getAttribute("aria-hidden")).toBe("true");
  const chat = screen.getByTestId("resident-chat");

  const release = workspacePreparation(second).register("destination-stage", () => false);
  try {
    switchTo(second);
    flush();
    expect(screen.getByTestId("opening-workspace").textContent).toBe("project:" + second);
    expect(screen.queryByTestId("published-chat-list")).toBeNull();
    await waitFor(() => expect(screen.getByTestId("blocking-workspace").textContent).toBe("destination-stage"));
    expect(screen.getByTestId("shell-workspace-veil").hasAttribute("aria-hidden")).toBe(false);
    expect(screen.getByTestId("resident-chat")).toBe(chat);
  } finally {
    release();
  }

  flush();
  expect(screen.getByTestId("blocking-workspace").textContent).toBe("paint");
  expect(screen.queryByTestId("published-chat-list")).toBeNull();
  await waitFor(() => expect(screen.getByTestId("published-chat-list").textContent).toBe(second));
  expect(screen.getByTestId("shell-workspace-veil").getAttribute("aria-hidden")).toBe("true");
  expect(screen.getByTestId("resident-chat")).toBe(chat);
});

it("veils a project unless its own foreground launch already painted it", async () => {
  const appStore = createAppStore();
  const shell = createShellStore("connected");
  const projects = createProjectsStore(() => null, { onProjectEvent: () => () => undefined });
  const recents = createRecentsStore();
  const client = stubClient({ listProjectSessions: async () => ({ sessions: [], total: 0 }) });
  const projectSessions = createProjectSessionsStore(() => client, { onSessionEvent: () => () => undefined });
  const { workspaceVeilKey, dispose } = createRoot((dispose) => {
    const { stageScope } = createWorkspaceIdentity({ appStore, shell, projects });
    const presentation = createShellWorkspacePresentation({
      appStore, shell, projects, recents, projectSessions, stageScope, nav: () => "projects",
    });
    return { workspaceVeilKey: presentation.workspaceVeilKey, dispose };
  });
  shell.beginStageSwitch({ projectId: "p", kind: "cross-project" });
  expect(workspaceVeilKey()).toBe("project:p");

  shell.openLaunch("l");
  shell.bindLaunch("l", { projectId: "p", sessionId: "s" });
  shell.beginStageSwitch({ projectId: "p", kind: "cross-project" });
  expect(workspaceVeilKey()).toBeNull();

  shell.closeLaunch("l");
  expect(workspaceVeilKey()).toBe("project:p");
  dispose();
});

it("holds a bound launch chat until its admitted user message arrives or the session errors", () => {
  const appStore = createAppStore();
  const shell = createShellStore("connected");
  const projects = createProjectsStore(() => null, { onProjectEvent: () => () => undefined });
  const recents = createRecentsStore();
  const client = stubClient({ listProjectSessions: async () => ({ sessions: [], total: 0 }) });
  const projectSessions = createProjectSessionsStore(() => client, { onSessionEvent: () => () => undefined });
  const { chatPayloadAvailable, dispose } = createRoot((dispose) => {
    const { stageScope } = createWorkspaceIdentity({ appStore, shell, projects });
    const presentation = createShellWorkspacePresentation({
      appStore, shell, projects, recents, projectSessions, stageScope, nav: () => "projects",
    });
    return { chatPayloadAvailable: presentation.chatPayloadAvailable, dispose };
  });

  const bound = { projectId: "p", sessionId: "s" };
  const other = { projectId: "p", sessionId: "other" };
  expect(chatPayloadAvailable(bound)).toBe(true);

  shell.openLaunch("l");
  shell.bindLaunch("l", bound);
  expect(chatPayloadAvailable(other)).toBe(true);
  expect(chatPayloadAvailable(bound)).toBe(false);

  // An idle bootstrap with only the internal system boundary keeps the launch on screen.
  appStore.actions.beginSessionResumeSwitch("lock-1");
  appStore.actions.setCurrentSession({ id: "s", project_id: "p", status: "idle" } as never);
  appStore.actions.installTranscriptBaseline(
    "s",
    [{ id: "sys-1", role: "system", content: "", seq: 1, ord: 1, status: "complete", created_at: "2026-12-06T00:00:00Z" } as never],
    1,
  );
  expect(chatPayloadAvailable(bound)).toBe(false);

  completeChatHydrationAndReplay(appStore);
  expect(chatPayloadAvailable(bound)).toBe(false);

  // Conclusive session failure exits the wait so normal error recovery is reachable.
  appStore.actions.setCurrentSession({ id: "s", project_id: "p", status: "error" } as never);
  expect(chatPayloadAvailable(bound)).toBe(true);

  // Back to idle without a user row: still waiting until the user row arrives over SSE.
  appStore.actions.setCurrentSession({ id: "s", project_id: "p", status: "idle" } as never);
  expect(chatPayloadAvailable(bound)).toBe(false);

  appStore.actions.upsertMessage({
    id: "usr-1", role: "user", content: "Build a tic tac game", seq: 2, ord: 2, status: "complete", created_at: "2026-12-06T00:00:01Z",
  } as never);
  expect(chatPayloadAvailable(bound)).toBe(true);

  // Explicit navigation clears the launch binding immediately.
  const next = { projectId: "p", sessionId: "s2" };
  shell.openLaunch("l2");
  shell.bindLaunch("l2", next);
  expect(chatPayloadAvailable(next)).toBe(false);
  shell.clearToHome();
  expect(chatPayloadAvailable(next)).toBe(true);

  dispose();
});
