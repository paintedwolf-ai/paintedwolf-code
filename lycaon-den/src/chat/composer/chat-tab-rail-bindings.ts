import { createSignal, type Accessor } from "solid-js";
import type { WorkflowRun, WorkflowSummary } from "../../api/types.ts";
import type { GitScope } from "../../components/git-repo-scope.ts";
import { createClaimable } from "../../platform/interaction/claimable.ts";

export type ChatTabWorkflowsBinding = {
  workflowPickerOpen: Accessor<boolean>;
  workflowError: Accessor<string | null>;
  workflowBusy: Accessor<boolean>;
  onExit: (run: WorkflowRun) => void;
  onPause: () => void;
  onResume: () => void;
  onAdvance: () => void;
  onReviewInChat: () => void;
  onOpenPicker: () => void;
  onClosePicker: () => void;
  /** Arm a catalog workflow — start on the next composer send. */
  onArmWorkflow: (workflow: WorkflowSummary) => void;
  onJumpToRun: (run: import("../../api/types.ts").WorkflowRun) => void;
};

export type ChatTabGitBinding = {
  projectId: string;
  rootRefs: readonly import("../../api/project-path.ts").ResolveProjectRoot[];
  /** True while a Git-tab mutation is in flight. */
  busy: Accessor<boolean>;
  /** Reads repositories and status without holding `busy`. */
  onRefreshRepos: () => Promise<void>;
  onScopePin: (pin: GitScope | null) => void;
  onSelectRepo: (repoId: string) => void;
  onInit: (rootId: string) => void;
  onCommit: (message: string, options?: { sign?: boolean }) => Promise<boolean>;
  onStash: () => void;
  onDraftMessage: () => Promise<string>;
  onListBranches: () => Promise<import("../../api/types.ts").GitBranchEntry[]>;
  onCheckout: (branch: string, create: boolean) => Promise<void>;
  onDiscard: () => void;
  onPush: () => void;
  onPull: () => void;
  /** Ask the coordinator to commit all uncommitted work in logical groups. */
  onGroupCommit: () => void;
  onRefreshWorktree: () => Promise<
    import("../../api/types.ts").GitWorktreeView | undefined
  >;
  onBindWorktree: (
    repoId: string,
    branch?: string,
  ) => Promise<import("../../api/types.ts").GitWorktreeView>;
  onLandWorktree: () => Promise<
    import("../../chat/actions/git-actions.ts").WorktreeLandOutcome
  >;
  onUnbindWorktree: () => Promise<void>;
  onListWorktrees?: (
    repoId: string,
  ) => Promise<import("../../api/types.ts").GitWorktreesView | undefined>;
  onSelectWorktree?: (
    repoId: string,
    entry: import("../../api/types.ts").GitWorktreeEntry,
  ) => Promise<void>;
  onClearWorktreePin?: (
    repoId: string,
    nextWorktreeId?: string,
  ) => Promise<void>;
  onOpenInFiles?: () => void;
};

export type ChatTabRailBindings = {
  /** The session these actions act on. */
  sessionId: string;
  workflows: ChatTabWorkflowsBinding;
  git: ChatTabGitBinding;
  onCancelWorker: (workerId: string) => void;
  /** Worker awaiting cancellation acknowledgement. */
  cancellingWorkerId: Accessor<string | null>;
};

const bindings = createClaimable<ChatTabRailBindings>();
const [sessionRevision, bumpSessionRevision] = createSignal(0);

/** Only the owning resident chat can release its bindings. */
export function setChatTabRailBindings(
  next: ChatTabRailBindings | null,
  claimToken: object,
): void {
  const previousSession = bindings.get()?.sessionId;
  if (next !== null) bindings.claim(next, claimToken);
  else bindings.release(claimToken);
  if (bindings.get()?.sessionId !== previousSession) bumpSessionRevision(revision => revision + 1);
}

/** The session whose chat view currently serves the tab rail; tracked. */
export function chatTabRailSessionId(): string | null {
  sessionRevision();
  return bindings.get()?.sessionId ?? null;
}

export function chatTabRailBindings(): ChatTabRailBindings | null {
  return bindings.get();
}
