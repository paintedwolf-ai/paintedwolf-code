import { createEffect, createSignal, untrack, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { createProjectsStore } from "../../store/projects-store.ts";
import { projectIdForPath } from "../../store/app-state.ts";
import { currentChatId, resolveGitWorktreeTarget } from "../../store/git-cache-actions.ts";
import { repoWorktreeChoice } from "../git/git-worktree-inspection.ts";
import { loadWorktreeInventory } from "../git/worktree-inventory.ts";
import { valueOf } from "../../store/load-state.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { resolveScope, type GitScope } from "../git-repo-scope.ts";
import type { ChatTabGitBinding } from "../../chat/composer/chat-tab-rail-bindings.ts";
import {
  bindWorktree,
  checkoutBranch,
  commitChanges,
  discardAll,
  draftCommitMessage,
  initRepo,
  landWorktree,
  listBranches,
  pullChanges,
  pushChanges,
  refreshWorktree,
  reviewDiscard,
  stashChanges,
  unbindWorktree,
} from "../../chat/actions/git-actions.ts";
import { refreshGitStatus, settleGitWrites } from "../../chat/actions/git-status-reads.ts";
import { setFilesStagePaneMode } from "../../files/review/review-pane.ts";
import { openFilesSurface } from "../../platform/navigation/open-files-surface.ts";

type ChatGitOptions = {
  appStore: Accessor<AppStore>;
  projects: Accessor<ReturnType<typeof createProjectsStore>>;
  projectDir: Accessor<string>;
  projectId: Accessor<string>;
  sessionId: Accessor<string>;
  clientOrThrow: () => LycaonClient;
  chatNotices: () => { reportError: (error: unknown) => unknown };
  sendWithStreamFollow: (payload: { text: string }) => unknown;
};

function groupCommitPrompt(rootPath: string): string {
  const path = rootPath.trim();
  if (!path) {
    return "please check in all uncommitted work locally in logical groups";
  }
  return `please check in all uncommitted work locally in logical groups under ${path}`;
}

export function createChatGitBinding(options: ChatGitOptions) {
  const { appStore, projects, projectDir, projectId, sessionId,
    clientOrThrow, chatNotices, sendWithStreamFollow } = options;
  const gitProjectId = () =>
    projectIdForPath(projects().state.projects, projectDir()) ??
    appStore().state.currentSession?.project_id ??
    "";

  const gitSessionId = () => sessionId()?.trim() || undefined;

  const gitResolvedScope = (): GitScope =>
    resolveScope(
      appStore().state.gitRepos ?? [],
      appStore().state.gitActiveRepoId ?? "",
      appStore().state.gitScopePin ?? null,
    );

  const gitScopedRepoId = (): string | undefined => {
    const scope = gitResolvedScope();
    if (scope.kind === "repo") return scope.repoId;
    // Until the repository set loads, writes target the repository whose status is shown.
    if (appStore().state.gitRepos !== undefined) return undefined;
    return valueOf(appStore().state.gitStatus)?.repo_id?.trim() || undefined;
  };

  const gitScopedRootPath = (): string => {
    const scope = gitResolvedScope();
    if (scope.kind !== "repo") return "";
    const entry = (appStore().state.gitRepos ?? []).find(
      (r) => r.available && r.repo_id === scope.repoId,
    );
    const rootId = entry?.root_ids[0]?.trim() ?? "";
    if (!rootId) return "";
    const roots =
      (
        projects().byId(projectId()) ??
        projects().state.projects.find((p) => p.id === projectId())
      )?.roots ?? [];
    return roots.find((r) => r.id === rootId)?.path?.trim() ?? "";
  };

  const [gitBusy, setGitBusy] = createSignal(false);
  const runGitAction = async (action: (projectId: string) => Promise<unknown>): Promise<boolean> => {
    const client = getLycaonClient();
    const projectId = gitProjectId();
    if (!client || !projectId || gitBusy()) return false;
    const notices = chatNotices();
    setGitBusy(true);
    try {
      await action(projectId);
      return true;
    } catch (err) {
      notices.reportError(err);
      return false;
    } finally {
      setGitBusy(false);
    }
  };

  let deferredRefresh = false;
  const runRefreshRepos = async (projectId: string) => {
    if (!getLycaonClient() || gitProjectId() !== projectId) return;
    try {
      await refreshGitStatus(appStore(), clientOrThrow(), projectId, gitSessionId());
    } catch (err) {
      chatNotices().reportError(err);
    }
  };

  // Git status follows the worktree the active repository shows; pick writers never call Git themselves.
  createEffect(() => {
    const pid = gitProjectId();
    const rid = gitScopedRepoId();
    if (!pid || !rid) return undefined;
    return { pid, rid, shown: repoWorktreeChoice(appStore(), pid, rid).shownWorktreeId ?? "" };
  }, (next, previous) => {
    if (!next || !previous || next.pid !== previous.pid || next.rid !== previous.rid) return;
    if (next.shown === previous.shown) return;
    untrack(() => {
      if (!getLycaonClient()) return;
      void refreshGitStatus(appStore(), clientOrThrow(), next.pid, gitSessionId(), {
        repoId: next.rid,
        refreshSet: false,
      }).catch((err: unknown) => chatNotices().reportError(err));
    });
  });

  const binding = (): ChatTabGitBinding => ({
  projectId: projectId(),
  rootRefs:
    (
      projects().byId(projectId()) ??
      projects().state.projects.find(
        (p) => p.id === projectId(),
      )
    )?.roots ?? [],
  busy: gitBusy,
  // Reads never hold `busy`; if a write is in flight, return promptly and
  // schedule one follow-up refresh once it settles.
  onRefreshRepos: async () => {
    const projectId = gitProjectId();
    if (!getLycaonClient() || !projectId) return;
    if (gitBusy()) {
      if (!deferredRefresh) {
        deferredRefresh = true;
        void settleGitWrites(appStore()).then(() => {
          deferredRefresh = false;
          return runRefreshRepos(projectId);
        });
      }
      return;
    }
    await runRefreshRepos(projectId);
  },
  onScopePin: (pin) => {
    appStore().actions.setGitScopePin(pin);
  },
  onSelectRepo: (repoId) =>
    void runGitAction((pid) =>
      refreshGitStatus(
        appStore(),
        clientOrThrow(),
        pid,
        gitSessionId(),
        { repoId, refreshSet: false },
      ),
    ),
  onInit: (rootId) => {
    if (!rootId.trim()) return;
    void runGitAction((pid) =>
      initRepo(
        appStore(),
        clientOrThrow(),
        pid,
        rootId,
        gitSessionId(),
      ),
    );
  },
  onCommit: async (message, options) => {
    const repoId = gitScopedRepoId();
    if (!repoId) return false;
    return runGitAction((pid) =>
      commitChanges(
        appStore(),
        clientOrThrow(),
        pid,
        repoId,
        message,
        gitSessionId(),
        undefined,
        options?.sign ? { sign: true } : undefined,
      ),
    );
  },
  onStash: () => {
    const repoId = gitScopedRepoId();
    if (!repoId) return;
    void runGitAction((pid) =>
      stashChanges(
        appStore(),
        clientOrThrow(),
        pid,
        repoId,
        gitSessionId(),
      ),
    );
  },
  onDraftMessage: async () => {
    const projectId = gitProjectId();
    const repoId = gitScopedRepoId();
    if (!projectId || !repoId) return "";
    const worktreeId = resolveGitWorktreeTarget(appStore().state, projectId, repoId);
    try {
      return await draftCommitMessage(
        clientOrThrow(),
        projectId,
        repoId,
        gitSessionId(),
        worktreeId,
      );
    } catch (err) {
      chatNotices().reportError(err);
      return "";
    }
  },
  onListBranches: async () => {
    const projectId = gitProjectId();
    const repoId = gitScopedRepoId();
    if (!projectId || !repoId) return [];
    const worktreeId = resolveGitWorktreeTarget(appStore().state, projectId, repoId);
    return listBranches(clientOrThrow(), projectId, repoId, gitSessionId(), worktreeId);
  },
  onCheckout: async (branch, create) => {
    const projectId = gitProjectId();
    const repoId = gitScopedRepoId();
    if (!projectId || !repoId) throw new Error("Choose a repository first.");
    if (gitBusy()) throw new Error("A Git action is already running.");
    setGitBusy(true);
    try {
      await checkoutBranch(
        appStore(), clientOrThrow(), projectId, repoId,
        branch, create, gitSessionId(),
      );
    } finally {
      setGitBusy(false);
    }
  },
  onReviewDiscard: async () => {
    const projectId = gitProjectId();
    const repoId = gitScopedRepoId();
    if (!projectId || !repoId) return undefined;
    try {
      return await reviewDiscard(appStore(), clientOrThrow(), projectId, repoId, gitSessionId());
    } catch (err) {
      chatNotices().reportError(err);
      return undefined;
    }
  },
  onDiscard: async (version) => {
    const repoId = gitScopedRepoId();
    let current = true;
    if (repoId) {
      await runGitAction(async (pid) => {
        current = await discardAll(appStore(), clientOrThrow(), pid, repoId, version, gitSessionId());
      });
    }
    return current;
  },
  onPush: () => {
    const repoId = gitScopedRepoId();
    if (!repoId) return;
    void runGitAction((pid) =>
      pushChanges(
        appStore(),
        clientOrThrow(),
        pid,
        repoId,
        gitSessionId(),
      ),
    );
  },
  onPull: () => {
    const repoId = gitScopedRepoId();
    if (!repoId) return;
    void runGitAction((pid) =>
      pullChanges(
        appStore(),
        clientOrThrow(),
        pid,
        repoId,
        gitSessionId(),
      ),
    );
  },
  onGroupCommit: () => {
    if (gitResolvedScope().kind !== "repo" && (appStore().state.gitRepos?.length ?? 0) > 1) {
      return;
    }
    void sendWithStreamFollow({
      text: groupCommitPrompt(gitScopedRootPath()),
    });
  },
  onRefreshWorktree: async () => {
    const projectId = gitProjectId();
    const sessionId = gitSessionId();
    if (!projectId || !sessionId) return undefined;
    return refreshWorktree(
      clientOrThrow(),
      projectId,
      sessionId,
    );
  },
  onBindWorktree: async (repoId, branch) => {
    const projectId = gitProjectId();
    const sessionId = gitSessionId();
    if (!projectId || !sessionId) {
      throw new Error("project and session required");
    }
    if (gitBusy()) throw new Error("git busy");
    setGitBusy(true);
    try {
      return await bindWorktree(
        appStore(),
        clientOrThrow(),
        projectId,
        sessionId,
        repoId,
        branch,
      );
    } finally {
      setGitBusy(false);
    }
  },
  onLandWorktree: async () => {
    const projectId = gitProjectId();
    const sessionId = gitSessionId();
    if (!projectId || !sessionId) {
      throw new Error("project and session required");
    }
    if (gitBusy()) throw new Error("git busy");
    setGitBusy(true);
    try {
      return await landWorktree(
        appStore(),
        clientOrThrow(),
        projectId,
        sessionId,
      );
    } finally {
      setGitBusy(false);
    }
  },
  onUnbindWorktree: async () => {
    const projectId = gitProjectId();
    const sessionId = gitSessionId();
    if (!projectId || !sessionId) {
      throw new Error("project and session required");
    }
    if (gitBusy()) throw new Error("git busy");
    setGitBusy(true);
    try {
      return await unbindWorktree(
        appStore(),
        clientOrThrow(),
        projectId,
        sessionId,
      );
    } finally {
      setGitBusy(false);
    }
  },
  onLoadWorktrees: async (repoId) => {
    const projectId = gitProjectId();
    if (!projectId || !repoId.trim() || !getLycaonClient()) return;
    await loadWorktreeInventory(clientOrThrow(), projectId, currentChatId(appStore().state, projectId), repoId);
  },
  onOpenInFiles: () => {
    const pid = gitProjectId();
    if (!pid) return;
    setFilesStagePaneMode(pid, "files");
    openFilesSurface({ kind: "stage", projectId: pid });
  },
});
  return binding;
}
