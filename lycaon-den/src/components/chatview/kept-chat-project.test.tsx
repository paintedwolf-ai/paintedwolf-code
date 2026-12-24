import { render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, onTestFinished } from "vitest";
import { ChatView } from "./ChatView.tsx";
import { ChatTabChromeProvider } from "../../chat/composer/chat-tab-chrome.tsx";
import {
  chatTabRailBindings,
  type ChatTabGitBinding,
  type ChatTabRailBindings,
  type ChatTabWorkflowsBinding,
} from "../../chat/composer/chat-tab-rail-bindings.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { GitRepoEntry, Session, WorkflowRun, WorkflowSummary } from "../../api/types.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { registerOpenFilesSurfaceSink } from "../../platform/navigation/open-files-surface.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createRecentsStore } from "../../store/recents-store.ts";
import { mockProjectsStore } from "../../test/projects-fixture.ts";
import { resetWorktreeInventoryForTests } from "../git/worktree-inventory.ts";

type Side = "a" | "b";
type Call = { name: string; args: unknown[] };

const catalog: WorkflowSummary = {
  id: "plan", version: "1.0.0", icon: "route", featured: true, trigger: "/plan",
} as WorkflowSummary;

const idsOf = (side: Side) => [`project-${side}`, `session-${side}`, `repo-${side}`, `run-${side}`, `/work/${side}`];

const session = (side: Side): Session => ({
  id: `session-${side}`, root_session_id: `session-${side}`, project_id: `project-${side}`,
  workspace_path: `/work/${side}`, owner_person_id: "00000000-0000-4000-8000-000000000002",
  mode: "agent", started: true, posture: "build", status: "idle",
  created_at: "t", activity_at: "t", updated_at: "t",
}) as Session;

const run = (side: Side): WorkflowRun => ({
  id: `run-${side}`, session_id: `session-${side}`, project_id: `project-${side}`,
  workflow_id: "plan", workflow_version: "1.0.0", revision: 3, status: "running",
  current_phase: "work", start_message_id: "ask", created_at: "t", updated_at: "t",
  ui: { current_phase_label: "Working" },
}) as WorkflowRun;

const repo = (side: Side): GitRepoEntry => ({
  repo_id: `repo-${side}`, label: side, root_ids: [`project-${side}-root`], available: true,
  ahead: 1, behind: 0, dirty: true, staged_count: 0, unstaged_count: 1, changed_count: 1,
});

const tick = async () => {
  for (let turn = 0; turn < 40; turn += 1) {
    flush();
    await Promise.resolve();
  }
};

/** Records every call; a call without an answer stays open. */
function recordingClient(calls: Call[]): LycaonClient {
  const written = { repo_id: "repo-a" };
  const answers: Partial<Record<string, unknown>> = {
    listGitRepos: { repos: [repo("a")], active_repo_id: "repo-a" },
    createGitRepo: repo("a"),
    commitGit: written, stashGit: written, discardGit: written, checkoutGit: written, pushGit: written, pullGit: written,
    pauseWorkflowRun: run("a"), resumeWorkflowRun: run("a"), advanceWorkflowRun: run("a"), exitWorkflowRun: run("a"),
  };
  return new Proxy({}, {
    get: (_, property) => {
      if (typeof property === "symbol" || property === "then") return undefined;
      return (...args: unknown[]) => {
        calls.push({ name: property, args });
        return property in answers ? Promise.resolve(answers[property]) : new Promise(() => undefined);
      };
    },
  }) as LycaonClient;
}

function mountKeptChat() {
  const calls: Call[] = [];
  setLycaonClientForTest(recordingClient(calls));
  onTestFinished(registerOpenFilesSurfaceSink((target) => { calls.push({ name: "openFiles", args: [target] }); }));
  const appStore = createAppStore();
  const [inFront, setInFront] = createSignal<Side>("a");
  const show = (side: Side) => {
    appStore.actions.clearChatForSessionSwitch();
    appStore.actions.setCurrentSession(session(side));
    appStore.actions.setGitRepos([repo(side)], `repo-${side}`);
    appStore.actions.setWorkflowState(`session-${side}`, appStore.state.sessionViewEpoch, {
      activeWorkflowRun: run(side), workflowRuns: [run(side)], workflowCatalog: [catalog], blueprints: [],
    });
    setInFront(side);
    flush();
  };
  appStore.actions.setSidecarStatus("connected");
  show("a");
  render(() => (
    <ChatTabChromeProvider sessionKey="session-a">
      <ChatView
        appStore={appStore}
        recents={createRecentsStore()}
        projects={mockProjectsStore([wireProject("/work/a", "project-a"), wireProject("/work/b", "project-b")])}
        projectId="project-a"
        projectDir={`/work/${inFront()}`}
        sessionId="session-a"
        hasInitialPrompt={false}
        surfaceActive={inFront() === "a"}
        onOpenWorker={() => undefined}
        onOpenFiles={() => undefined}
        onSend={async (payload) => { calls.push({ name: "send", args: [payload] }); return true; }}
        onStop={() => undefined}
      />
    </ChatTabChromeProvider>
  ));
  flush();
  const page = chatTabRailBindings();
  if (!page) throw new Error("The chat page did not offer its actions.");
  /** What the chat in front shows, apart from the kept page. */
  const shown = () => JSON.stringify([
    appStore.state.gitRepos, appStore.state.gitStatus, appStore.state.gitScopePin,
    appStore.state.activeWorkflowRun, appStore.state.workflowRuns,
  ]);
  return { calls, page, show, shown };
}

type Action = { start: (page: ChatTabRailBindings) => unknown; reaches?: string };
type Callable<T> = { [K in keyof T]-?: NonNullable<T[K]> extends (...args: never[]) => unknown ? K : never }[keyof T];

// Every action a chat page offers has a row, so a new one cannot be left out.
const gitActions: Record<Exclude<Callable<ChatTabGitBinding>, "busy">, Action> = {
  onRefreshRepos: { start: ({ git }) => git.onRefreshRepos(), reaches: "listGitRepos" },
  onScopePin: { start: ({ git }) => git.onScopePin({ kind: "repo", repoId: "repo-a" }) },
  onSelectRepo: { start: ({ git }) => git.onSelectRepo("repo-a"), reaches: "" },
  onInit: { start: ({ git }) => git.onInit("project-a-root"), reaches: "createGitRepo" },
  onCommit: { start: ({ git }) => git.onCommit("message"), reaches: "commitGit" },
  onStash: { start: ({ git }) => git.onStash(), reaches: "stashGit" },
  onDraftMessage: { start: ({ git }) => git.onDraftMessage(), reaches: "draftGitCommitMessage" },
  onListBranches: { start: ({ git }) => git.onListBranches(), reaches: "listGitBranches" },
  onCheckout: { start: ({ git }) => git.onCheckout("topic", true), reaches: "checkoutGit" },
  onDiscard: { start: ({ git }) => git.onDiscard(), reaches: "discardGit" },
  onPush: { start: ({ git }) => git.onPush(), reaches: "pushGit" },
  onPull: { start: ({ git }) => git.onPull(), reaches: "pullGit" },
  onGroupCommit: { start: ({ git }) => git.onGroupCommit(), reaches: "send" },
  onRefreshWorktree: { start: ({ git }) => git.onRefreshWorktree(), reaches: "getGitWorktree" },
  onBindWorktree: { start: ({ git }) => git.onBindWorktree("repo-a", "topic"), reaches: "" },
  onLandWorktree: { start: ({ git }) => git.onLandWorktree(), reaches: "" },
  onUnbindWorktree: { start: ({ git }) => git.onUnbindWorktree(), reaches: "" },
  onLoadWorktrees: { start: ({ git }) => git.onLoadWorktrees?.("repo-a"), reaches: "" },
  onOpenInFiles: { start: ({ git }) => git.onOpenInFiles?.(), reaches: "openFiles" },
};

const workflowActions: Record<
  Exclude<Callable<ChatTabWorkflowsBinding>, "workflowPickerOpen" | "workflowError" | "workflowBusy">, Action
> = {
  onExit: { start: ({ workflows }) => workflows.onExit(run("a")), reaches: "exitWorkflowRun" },
  onPause: { start: ({ workflows }) => workflows.onPause(), reaches: "pauseWorkflowRun" },
  onResume: { start: ({ workflows }) => workflows.onResume(), reaches: "resumeWorkflowRun" },
  onAdvance: { start: ({ workflows }) => workflows.onAdvance(), reaches: "advanceWorkflowRun" },
  onReviewInChat: { start: ({ workflows }) => workflows.onReviewInChat() },
  onOpenPicker: { start: ({ workflows }) => workflows.onOpenPicker() },
  onClosePicker: { start: ({ workflows }) => workflows.onClosePicker() },
  onArmWorkflow: { start: ({ workflows }) => workflows.onArmWorkflow(catalog) },
  onJumpToRun: { start: ({ workflows }) => workflows.onJumpToRun(run("a")) },
};

const actions = Object.entries({ ...gitActions, ...workflowActions });

const start = (action: Action, page: ChatTabRailBindings) => {
  try {
    void Promise.resolve(action.start(page)).catch(() => undefined);
  } catch {
    // An action may refuse at once.
  }
};

const naming = (calls: readonly Call[], side: Side) =>
  calls.filter((call) => idsOf(side).some((id) => JSON.stringify(call.args).includes(id)));

beforeEach(() => resetWorktreeInventoryForTests());
afterEach(() => { setLycaonClientForTest(null); resetWorktreeInventoryForTests(); });

describe("a chat page kept open for project A", () => {
  it.each(actions)("%s acts on project A while its chat is in front", async (_, action) => {
    const { calls, page } = mountKeptChat();
    await tick();
    calls.length = 0;
    start(action, page);
    await tick();
    expect(naming(calls, "b")).toEqual([]);
    if (action.reaches === undefined) return;
    expect(naming(calls, "a").map((call) => call.name)).toEqual(
      expect.arrayContaining([action.reaches || expect.any(String)]),
    );
  });

  it.each(actions)("%s finishes on project A when a chat of project B comes to the front meanwhile", async (_, action) => {
    const { calls, page, show, shown } = mountKeptChat();
    await tick();
    calls.length = 0;
    start(action, page);
    show("b");
    const inFront = shown();
    await tick();
    expect(naming(calls, "b")).toEqual([]);
    expect(shown()).toBe(inFront);
    if (action.reaches) expect(calls.map((call) => call.name)).toContain(action.reaches);
  });

  it.each(actions)("%s leaves project B alone when started behind its chat", async (_, action) => {
    const { calls, page, show, shown } = mountKeptChat();
    await tick();
    show("b");
    await tick();
    calls.length = 0;
    const inFront = shown();
    start(action, page);
    await tick();
    expect(naming(calls, "b")).toEqual([]);
    expect(shown()).toBe(inFront);
  });
});
