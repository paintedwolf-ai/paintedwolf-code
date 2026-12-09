// Shared catalog of worktree inventories: the shapes a repository's worktree list takes for each chat, with the picks made before it loaded.
import type { GitWorktreeEntry, GitWorktreesView, Session } from "../api/types.ts";

export const CATALOG_PROJECT = "project-wt";
export const CATALOG_CHATS = ["chat-a", "chat-b"] as const;

export function worktreeEntry(worktreeId: string, overrides: Partial<GitWorktreeEntry> = {}): GitWorktreeEntry {
  return {
    worktree_id: worktreeId,
    kind: "linked",
    path: `/work/${worktreeId}`,
    branch: `feat/${worktreeId}`,
    detached: false,
    locked: false,
    prunable: false,
    available: true,
    managed: false,
    is_project_checkout: false,
    bound_to_session: false,
    created_by_chat: false,
    used_by_chat: false,
    worker_ids: [],
    status_cached: false,
    ...overrides,
  };
}

function projectEntry(worktreeId: string, overrides: Partial<GitWorktreeEntry> = {}): GitWorktreeEntry {
  return worktreeEntry(worktreeId, { kind: "primary", path: "/work/project", branch: "main", is_project_checkout: true, ...overrides });
}

function view(repoId: string, worktrees: GitWorktreeEntry[], ids: { project?: string; bound?: string } = {}): GitWorktreesView {
  return {
    repo_id: repoId,
    ...(ids.project ? { project_checkout_id: ids.project } : {}),
    ...(ids.bound ? { bound_worktree_id: ids.bound } : {}),
    worktrees: worktrees.map((w) => (w.worktree_id === ids.bound ? { ...w, bound_to_session: true } : w)),
  };
}

export type CatalogRepo = {
  repoId: string;
  /** Each chat's view of the repository. */
  views: Record<string, GitWorktreesView>;
};

export type CatalogPick = { chatId: string; repoId: string; worktreeId: string };

export type WorktreeInventoryShape = {
  name: string;
  repos: CatalogRepo[];
  /** Picks made before the inventory loaded. */
  picks: CatalogPick[];
};

function sameForChats(repoId: string, v: GitWorktreesView): CatalogRepo {
  return { repoId, views: Object.fromEntries(CATALOG_CHATS.map((chat) => [chat, v])) };
}

const R1 = "repo-one";
const R2 = "repo-two";

export const WORKTREE_INVENTORY_SHAPES: readonly WorktreeInventoryShape[] = [
  {
    name: "project folder only",
    repos: [sameForChats(R1, view(R1, [projectEntry("p1")], { project: "p1" }))],
    picks: [],
  },
  {
    name: "no binding",
    repos: [sameForChats(R1, view(R1, [projectEntry("p1"), worktreeEntry("w1")], { project: "p1" }))],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "w1" }],
  },
  {
    name: "binding",
    repos: [sameForChats(R1, view(R1, [projectEntry("p1"), worktreeEntry("b1")], { project: "p1", bound: "b1" }))],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "p1" }],
  },
  {
    name: "binding plus others",
    repos: [sameForChats(R1, view(R1, [
      projectEntry("p1"),
      worktreeEntry("b1"),
      worktreeEntry("w1", { last_activity_at: "2026-12-01T09:00:00Z" }),
      worktreeEntry("w2", { last_activity_at: "2026-12-05T09:00:00Z" }),
    ], { project: "p1", bound: "b1" }))],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "w2" }, { chatId: "chat-b", repoId: R1, worktreeId: "b1" }],
  },
  {
    name: "binding not available",
    repos: [sameForChats(R1, view(R1, [projectEntry("p1"), worktreeEntry("b1", { available: false }), worktreeEntry("w1")], { project: "p1", bound: "b1" }))],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "p1" }],
  },
  {
    name: "project checkout missing",
    repos: [sameForChats(R1, view(R1, [worktreeEntry("w1"), worktreeEntry("w2")]))],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "w1" }],
  },
  {
    name: "picked entry removed",
    repos: [sameForChats(R1, view(R1, [projectEntry("p1"), worktreeEntry("w1")], { project: "p1" }))],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "gone" }],
  },
  {
    name: "picked entry not available",
    repos: [sameForChats(R1, view(R1, [projectEntry("p1"), worktreeEntry("w1", { available: false })], { project: "p1" }))],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "w1" }],
  },
  {
    name: "two chats with different bindings",
    repos: [{
      repoId: R1,
      views: {
        "chat-a": view(R1, [projectEntry("p1"), worktreeEntry("ba"), worktreeEntry("bb")], { project: "p1", bound: "ba" }),
        "chat-b": view(R1, [projectEntry("p1"), worktreeEntry("ba"), worktreeEntry("bb")], { project: "p1", bound: "bb" }),
      },
    }],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "bb" }, { chatId: "chat-b", repoId: R1, worktreeId: "bb" }],
  },
  {
    name: "two repositories with one bad pick",
    repos: [
      sameForChats(R1, view(R1, [projectEntry("p1"), worktreeEntry("w1")], { project: "p1" })),
      sameForChats(R2, view(R2, [projectEntry("p2", { path: "/work/two" }), worktreeEntry("w2", { available: false })], { project: "p2" })),
    ],
    picks: [{ chatId: "chat-a", repoId: R1, worktreeId: "w1" }, { chatId: "chat-a", repoId: R2, worktreeId: "w2" }],
  },
];

/** The default a chat's repository shows without a pick. */
export function catalogDefault(v: GitWorktreesView): string | undefined {
  return v.bound_worktree_id ?? v.project_checkout_id;
}

/** Whether a pick survives the inventory: it is listed, on disk, and not the default. */
export function catalogPickSurvives(v: GitWorktreesView, worktreeId: string): boolean {
  const entry = v.worktrees.find((w) => w.worktree_id === worktreeId);
  return Boolean(entry?.available) && worktreeId !== catalogDefault(v);
}

export function catalogSession(chatId: string, projectId = CATALOG_PROJECT): Session {
  return {
    id: chatId,
    root_session_id: chatId,
    project_id: projectId,
    mode: "agent",
    started: true,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    workspace_path: "/work/project",
    posture: "build",
  } as Session;
}
