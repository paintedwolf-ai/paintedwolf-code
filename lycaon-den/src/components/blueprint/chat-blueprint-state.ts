import { createEffect, createSignal, untrack, type Accessor } from "solid-js";
import type {
  Blueprint,
  BlueprintTask,
  BlueprintTasksError,
  Project,
  WorkflowRun,
  WorkflowSummary,
} from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeStaleReview } from "../../api/vocab-groups.generated.ts";
import { refreshWorkflowState } from "../../chat/workflow/workflow-actions.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { boundBlueprintRelPath } from "../../blueprint/blueprint-path.ts";
import type { BlueprintChoiceTransition } from "../../blueprint/blueprint-inline-card-model.ts";
import {
  markBlueprintWorkspaceOffered,
  blueprintWorkspaceOffered,
  blueprintWorkspaceOfferKey,
  type BlueprintReviewView,
} from "../../blueprint/blueprint-workspace-modal.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { isBlueprintWorkflowRun } from "../../workflow/workflows-drawer-model.ts";
import type { ProjectFileDocumentSession } from "../../files/components/project-files-view-props.ts";
import { saveProjectFileDocument } from "../../files/documents/project-file-document-save.ts";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";
import { editorReplica } from "../../files/documents/editor-document.ts";
import { fileBufferKey, type FileBufferKey } from "../../files/components/project-files-model.ts";
import { setFilesTreeCollapsed } from "../../files/tree/files-tree-window-state.ts";
import { transcriptViewportForSession } from "../../chat/stream/transcript-viewport.tsx";

type LycaonClient = NonNullable<ReturnType<typeof getLycaonClient>>;

/** The chat binds blueprints by path; the host addresses them by id. */
async function blueprintIdAtPath(
  client: LycaonClient,
  projectId: string,
  path: string,
): Promise<string> {
  const [summary] = await client.listBlueprints(projectId, { path });
  if (!summary) throw new Error("This blueprint is no longer in the project.");
  return summary.id;
}

async function blueprintAtPath(
  client: LycaonClient,
  projectId: string,
  path: string,
): Promise<Blueprint> {
  const id = await blueprintIdAtPath(client, projectId, path);
  return client.getBlueprint(projectId, id);
}

/** Reads the exact committed text shown by an open Files buffer, if present. */
function readBufferBaseContent(targetProjectId: string, key: FileBufferKey | null): string | null {
  if (!key) return null;
  const buffer = projectFilesState(targetProjectId).byKey[key];
  if (!buffer) return null;
  if (buffer.documentId) {
    const replica = editorReplica(buffer.documentId);
    if (replica) return replica.baseText;
  }
  if (buffer.content.state === "source") {
    return buffer.content.base;
  }
  return null;
}

export type ChatBlueprintStateDeps = {
  appStore: AppStore;
  projects: readonly Project[];
  sessionId: Accessor<string>;
  projectDir: Accessor<string>;
  catalogRun: Accessor<WorkflowRun | null | undefined>;
  /** Workflow catalog — decides which runs carry blueprint affordances. */
  catalog: Accessor<readonly WorkflowSummary[]>;
  workflowsOpen: Accessor<boolean>;
  setWorkflowsOpen: (open: boolean) => void;
  withWorkflow: (fn: () => Promise<void>) => void;
  clientOrThrow: () => NonNullable<ReturnType<typeof getLycaonClient>>;
  onOpenFiles: () => void;
  /** Ends the active run — the host action behind Reject. */
  exitWorkflow: (reason?: string) => void;
};

const BLUEPRINT_TASKS_UNSAVED_MESSAGE =
  "Tasks do not match your unsaved edits. Save before approving.";

const BLUEPRINT_TASKS_STALE_MESSAGE =
  "Tasks do not match the current blueprint text. Reload before approving.";

const BLUEPRINT_TASKS_MISSING_MESSAGE =
  "Blueprint tasks are unavailable from the server. Reload before approving.";

type BlueprintApprovalDecision =
  | { allowed: true }
  | {
      allowed: false;
      reason:
        | "not_awaiting"
        | "loading"
        | "failed"
        | "no_client"
        | "no_document"
        | "unsaved_draft"
        | "stale"
        | "tasks_error"
        | "tasks_missing";
      message: string;
    };

type BlueprintRead =
  | { status: "loading" | "failed"; value?: Blueprint; finishedAt?: number }
  | { status: "ready"; value: Blueprint; finishedAt: number };

export type ChatBlueprintState = {
  name: Accessor<string | null>;
  reviewOpen: Accessor<boolean>;
  reviewView: Accessor<BlueprintReviewView>;
  error: Accessor<string | null>;
  warning: Accessor<string | null>;
  activeBlueprintPath: Accessor<string | null>;
  selectedBlueprintPath: Accessor<string | null>;
  awaitingApproval: Accessor<boolean>;
  canApprove: Accessor<boolean>;
  choiceTransitions: Accessor<readonly BlueprintChoiceTransition[]>;
  blueprintChangedWarning: Accessor<boolean>;
  reject: () => void;
  composerPlaceholder: Accessor<string | undefined>;
  openReview: (opts?: { blueprintPath?: string; view?: BlueprintReviewView }) => void;
  closeReview: (expectedInstance?: number) => void;
  reviewInstance: () => number;
  openInFiles: () => void;
  setDocumentSession: (session: ProjectFileDocumentSession | null) => void;
  savePendingEdits: () => Promise<boolean>;
  approve: (blueprintPath?: string, options?: { reviewedContent?: string | null }) => void;
  fireChoiceTransition: (transitionId: string) => void;
  scrollToBlueprintCard: () => void;
  bindBlueprintPath: (blueprintPath: string) => void;
  blueprintWarningFor: (blueprintPath: string) => string | null;
  blueprintLoadingFor: (blueprintPath: string) => boolean;
  inlineApprovalDecisionFor: (blueprintPath: string) => BlueprintApprovalDecision;
  inlineApprovalFor: (blueprintPath: string) => "ready" | "failed" | "blocked";
  retryBlueprint: (blueprintPath: string) => void;
  /** The title from the same read as the text; null while no read has a value. */
  blueprintTitleFor: (blueprintPath: string) => string | null;
  blueprintContentFor: (blueprintPath: string) => string | null;
  blueprintDisplayContentFor: (blueprintPath: string) => string | null;
  blueprintTasksFor: (blueprintPath: string) => readonly BlueprintTask[] | null;
  blueprintTasksErrorFor: (blueprintPath: string) => BlueprintTasksError | null;
  blueprintTasksMissingFor: (blueprintPath: string) => boolean;
  reviewServerContent: Accessor<string | null>;
  reviewDisplayContent: Accessor<string | null>;
  reviewTasks: Accessor<readonly BlueprintTask[] | null>;
  reviewTasksError: Accessor<BlueprintTasksError | null>;
  reviewTasksMissing: Accessor<boolean>;
  reviewTasksLoading: Accessor<boolean>;
  reviewTasksStale: Accessor<boolean>;
  reviewTasksStaleMessage: Accessor<string | null>;
  reviewApprovalDecision: Accessor<BlueprintApprovalDecision>;
  reviewCanApprove: Accessor<boolean>;
};

async function sha256Hex(value: string): Promise<string> {
  const digest = await globalThis.crypto.subtle.digest("SHA-256", new TextEncoder().encode(value));
  return Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

export function createChatBlueprintState(deps: ChatBlueprintStateDeps): ChatBlueprintState {
  // Loaded blueprints outlive their run; a run patch never swaps text for the placeholder.
  const [reads, setReads] = createSignal<ReadonlyMap<string, BlueprintRead>>(new Map());
  const [reviewOpen, setReviewOpen] = createSignal(false);
  const [reviewView, setReviewView] = createSignal<BlueprintReviewView>("preview");
  const [error, setError] = createSignal<string | null>(null);
  const [revisionChangedAtReview, setRevisionChangedAtReview] = createSignal(false);
  const [returnToDrawerOnEditEnd, setReturnToDrawerOnEditEnd] = createSignal(false);
  const [boundBlueprintPath, setBoundBlueprintPath] = createSignal<string | null>(null);

  let lastBlueprintRevision = "";
  let lastRevisionAwaiting = false;
  let lastBlueprintScope = "";
  let reviewInstance = 0;
  let documentSession: ProjectFileDocumentSession | null = null;
  const fetchSeq = new Map<string, number>();
  let finishCounter = 0;

  /** The catalog run when its recipe declares a blueprint, else null. */
  const blueprintRun = (): WorkflowRun | null => {
    const run = deps.catalogRun();
    return isBlueprintWorkflowRun(run, deps.catalog()) ? (run ?? null) : null;
  };

  // The bound run path wins so a retargeted file stays the open document.
  const activeBlueprintPath = () => {
    const runPath = blueprintRun()?.blueprint_path?.trim();
    if (runPath) return runPath;
    return boundBlueprintPath()?.trim() || null;
  };

  const projectId = () => {
    const fromSession = deps.appStore.state.currentSession?.project_id?.trim();
    if (fromSession) return fromSession;
    const dir = deps.projectDir()?.trim();
    if (!dir) return "";
    const hit = deps.projects.find((p) =>
      (p.roots ?? []).some((r) => r.path === dir || dir.startsWith(r.path + "/")),
    );
    return hit?.id?.trim() ?? "";
  };

  const selectedBlueprintPath = () => boundBlueprintRelPath(activeBlueprintPath()) || null;

  const awaitingApproval = () => {
    if (!blueprintRun()) return false;
    return deps.catalogRun()?.ui?.human_approval_awaiting === true;
  };

  // Approving needs the run's revision for stale-command rejection, so the
  // button only arms once that revision is actually in hand.
  const canApprove = () => {
    if (!awaitingApproval()) return false;
    const run = deps.catalogRun();
    return Boolean(run?.id?.trim() && run.revision);
  };

  /** Refreshes stale run state and rethrows a stale review as friendly copy. */
  const rethrowRevisionConflict = async (
    err: unknown,
    copy: string,
    context: {
      sessionId: string;
      projectId: string;
      projectDir: string;
      runId: string;
      blueprintPath?: string;
      refreshBlueprint?: boolean;
    },
  ): Promise<void> => {
    if (err instanceof LycaonApiError && isApiErrorCodeStaleReview(err.code)) {
      // Closing or reopening the review keeps its run, and the person must still learn of the refusal.
      const sameRun = () =>
        deps.catalogRun()?.id === context.runId &&
        deps.sessionId() === context.sessionId &&
        projectId() === context.projectId;
      if (!sameRun()) return;
      if (context.refreshBlueprint && context.blueprintPath) {
        // Block another approval before the workflow refresh can yield.
        fetchBlueprint(context.blueprintPath, context.projectId);
        if (awaitingApproval()) setRevisionChangedAtReview(true);
      }
      await refreshWorkflowState(
        deps.appStore,
        deps.clientOrThrow(),
        context.sessionId,
        context.projectDir,
        deps.projects,
      ).catch(() => undefined);
      if (!sameRun()) return;
      throw new Error(copy);
    }
    throw err;
  };

  const choiceTransitions = () => {
    if (!awaitingApproval()) return [];
    const raw = deps.catalogRun()?.ui?.choice_transitions;
    if (!raw?.length) return [];
    return raw.map((arm) => ({
      id: arm.id,
      label: arm.label,
      armed: arm.armed,
    }));
  };

  const blueprintChangedWarning = () => awaitingApproval() && revisionChangedAtReview();
  const warning = () => {
    if (blueprintChangedWarning()) return "Blueprint changed — approve again to implement.";
    const missing = blueprintRun()?.ui?.blueprint_missing ?? [];
    return missing.length > 0 ? `Blueprint cannot be approved yet — it still needs ${missing.join(", ")}.` : null;
  };

  const composerPlaceholder = () => {
    if (!awaitingApproval()) return undefined;
    return "Request changes here — approve on the blueprint card";
  };

  const clientTokens = new WeakMap<object, number>();
  let nextClientToken = 0;
  const clientIdentity = (client: object | null): number => {
    if (!client) return 0;
    let id = clientTokens.get(client);
    if (id === undefined) {
      nextClientToken += 1;
      id = nextClientToken;
      clientTokens.set(client, id);
    }
    return id;
  };

  // Bind read state to project, path, run, connection client, and observed plan revision.
  const blueprintKeyForProject = (
    targetProjectId: string,
    blueprintPath: string,
    runId = blueprintRun()?.id ?? "",
    clientId = clientIdentity(getLycaonClient()),
    planStamp = deps.catalogRun()?.ui?.plan_revision_at ?? "",
  ) => `${targetProjectId}\0${blueprintPath.trim()}\0${runId}\0${clientId}\0${planStamp}`;
  const blueprintKey = (blueprintPath: string) => blueprintKeyForProject(projectId(), blueprintPath);
  const readFor = (path: string) => reads().get(blueprintKey(path));
  const latestReadValue = (
    targetProjectId: string,
    blueprintPath: string,
    clientId: number,
    runId?: string,
  ): Blueprint | undefined => {
    const prefix = runId !== undefined
      ? `${targetProjectId}\0${blueprintPath.trim()}\0${runId}\0${clientId}\0`
      : `${targetProjectId}\0${blueprintPath.trim()}\0`;
    let latest: Blueprint | undefined;
    let latestFinish = -1;
    for (const [k, entry] of reads()) {
      if (!entry.value || !k.startsWith(prefix)) continue;
      if (runId === undefined) {
        const parts = k.split("\0");
        if (parts[3] !== String(clientId)) continue;
      }
      const finish = entry.finishedAt ?? 0;
      if (finish >= latestFinish) {
        latestFinish = finish;
        latest = entry.value;
      }
    }
    return latest;
  };
  const displayValueFor = (path: string): Blueprint | undefined => {
    const exact = readFor(path)?.value;
    if (exact) return exact;
    if (blueprintRun()) return undefined;
    return latestReadValue(projectId(), path, clientIdentity(getLycaonClient()));
  };
  const blueprintTitleFor = (path: string) => {
    const value = displayValueFor(path);
    return value ? value.title.trim() || "Blueprint" : null;
  };
  const name = () => {
    const path = activeBlueprintPath();
    return path ? blueprintTitleFor(path) : null;
  };

  const blueprintContentFor = (path: string) => displayValueFor(path)?.content ?? null;

  const blueprintDisplayContentFor = (path: string) =>
    displayValueFor(path)?.display_content ?? null;

  const blueprintTasksFor = (path: string): readonly BlueprintTask[] | null => {
    const read = readFor(path);
    return read?.status === "ready" ? (read.value.tasks ?? null) : null;
  };

  const blueprintTasksErrorFor = (path: string): BlueprintTasksError | null => {
    const read = readFor(path);
    return read?.status === "ready" ? (read.value.tasks_error ?? null) : null;
  };

  // One rule decides whether a read carries server-parsed tasks that can be approved.
  const readTasksApprovalDecision = (
    read: BlueprintRead | undefined,
  ): BlueprintApprovalDecision => {
    if (read?.status === "failed") {
      return {
        allowed: false,
        reason: "failed",
        message: "Could not load the current blueprint.",
      };
    }
    if (read?.status !== "ready") {
      return {
        allowed: false,
        reason: "loading",
        message: "Loading tasks…",
      };
    }
    if (read.value.tasks_error) {
      return {
        allowed: false,
        reason: "tasks_error",
        message: read.value.tasks_error.message || read.value.tasks_error.reason,
      };
    }
    if (!read.value.tasks?.length) {
      return {
        allowed: false,
        reason: "tasks_missing",
        message: BLUEPRINT_TASKS_MISSING_MESSAGE,
      };
    }
    return { allowed: true };
  };

  // A cached preview stays visible during a refresh. Only a completed
  // read of the current plan can authorize approval from the transcript.
  const blueprintLoadingFor = (path: string) => {
    const read = readFor(path);
    return read?.status === "loading" && !read.value;
  };
  const inlineApprovalDecisionFor = (path: string): BlueprintApprovalDecision => {
    if (!canApprove() || activeBlueprintPath() !== path.trim()) {
      return {
        allowed: false,
        reason: "not_awaiting",
        message: "Blueprint is not ready for approval.",
      };
    }
    if (!getLycaonClient()) {
      return {
        allowed: false,
        reason: "no_client",
        message: "Not connected to the host.",
      };
    }
    return readTasksApprovalDecision(readFor(path));
  };
  const blueprintTasksMissingFor = (path: string): boolean => {
    const decision = inlineApprovalDecisionFor(path);
    return !decision.allowed && decision.reason === "tasks_missing";
  };
  const inlineApprovalFor: ChatBlueprintState["inlineApprovalFor"] = (path) => {
    const decision = inlineApprovalDecisionFor(path);
    if (decision.allowed) return "ready";
    return decision.reason === "failed" ? "failed" : "blocked";
  };

  const activeRead = () => {
    const path = activeBlueprintPath();
    return path ? readFor(path) : undefined;
  };
  const openReviewBuffer = () => {
    const key = documentBufferKey();
    return key ? projectFilesState(projectId()).byKey[key] : undefined;
  };
  const reviewServerContent = () => activeRead()?.value?.content ?? null;
  const reviewDisplayContent = () => activeRead()?.value?.display_content ?? null;
  const reviewTasksLoading = () => activeRead()?.status === "loading";
  const reviewTasksStale = () => {
    const buf = openReviewBuffer();
    if (buf?.dirty) return true;
    const read = activeRead();
    if (!buf || read?.status !== "ready") return false;
    const base = readBufferBaseContent(projectId(), documentBufferKey());
    return base !== null && base !== read.value.content;
  };
  const reviewTasksStaleMessage = (): string | null => {
    if (openReviewBuffer()?.dirty) return BLUEPRINT_TASKS_UNSAVED_MESSAGE;
    return reviewTasksStale() ? BLUEPRINT_TASKS_STALE_MESSAGE : null;
  };
  const reviewTasks = (): readonly BlueprintTask[] | null => {
    const read = activeRead();
    if (reviewTasksLoading() || reviewTasksStale() || read?.status !== "ready") return null;
    return read.value.tasks ?? null;
  };
  const reviewTasksError = (): BlueprintTasksError | null => {
    const read = activeRead();
    if (reviewTasksLoading() || reviewTasksStale() || read?.status !== "ready") return null;
    return read.value.tasks_error ?? null;
  };
  const reviewApprovalDecision = (): BlueprintApprovalDecision => {
    if (!canApprove()) {
      return {
        allowed: false,
        reason: "not_awaiting",
        message: "Blueprint is not ready for approval.",
      };
    }
    if (!getLycaonClient()) {
      return {
        allowed: false,
        reason: "no_client",
        message: "Not connected to the host.",
      };
    }
    if (reviewOpen() && !documentBufferKey()) {
      return {
        allowed: false,
        reason: "no_document",
        message: "The blueprint file is unavailable.",
      };
    }
    const buf = openReviewBuffer();
    if (buf?.dirty) {
      return {
        allowed: false,
        reason: "unsaved_draft",
        message: BLUEPRINT_TASKS_UNSAVED_MESSAGE,
      };
    }
    const read = activeRead();
    const readDecision = readTasksApprovalDecision(read);
    if (!readDecision.allowed) return readDecision;
    if (buf && read?.status === "ready") {
      const base = readBufferBaseContent(projectId(), documentBufferKey());
      if (base !== null && base !== read.value.content) {
        return {
          allowed: false,
          reason: "stale",
          message: BLUEPRINT_TASKS_STALE_MESSAGE,
        };
      }
    }
    return { allowed: true };
  };
  const reviewTasksMissing = (): boolean => {
    const decision = reviewApprovalDecision();
    return !decision.allowed && decision.reason === "tasks_missing";
  };
  const reviewCanApprove = () => reviewApprovalDecision().allowed;

  const fetchBlueprint = (blueprintPath: string, explicitProjectId?: string) => {
    const client = getLycaonClient();
    if (!client) return;
    const targetProjectId = explicitProjectId ?? projectId();
    const runId = blueprintRun()?.id ?? "";
    const clientId = clientIdentity(client);
    const planStamp = deps.catalogRun()?.ui?.plan_revision_at ?? "";
    const key = blueprintKeyForProject(targetProjectId, blueprintPath, runId, clientId, planStamp);
    const seq = (fetchSeq.get(key) ?? 0) + 1;
    fetchSeq.set(key, seq);
    const existing = reads().get(key);
    const cached =
      existing?.value ??
      latestReadValue(targetProjectId, blueprintPath, clientId, runId);
    const cachedFinish = existing?.finishedAt;
    const publish = (read: BlueprintRead) => {
      if (fetchSeq.get(key) === seq && getLycaonClient() === client) {
        setReads(prior => new Map(prior).set(key, read));
      }
    };
    publish({ status: "loading", value: cached, finishedAt: cachedFinish });
    void blueprintAtPath(client, targetProjectId, blueprintPath).then(
      value => publish({ status: "ready", value, finishedAt: ++finishCounter }),
      () => publish({ status: "failed", value: cached, finishedAt: cachedFinish }),
    );
  };

  const retryBlueprint = (path: string) => {
    if (inlineApprovalFor(path) === "failed") fetchBlueprint(path);
  };

  createEffect(() => {
    const path = activeBlueprintPath();
    return {
      scope: JSON.stringify([deps.sessionId(), blueprintRun()?.id, path]),
      approval: awaitingApproval(),
      revision: deps.catalogRun()?.ui?.plan_revision_at ?? "",
    };
  }, ({ scope, approval, revision }) => untrack(() => {
    if (scope !== lastBlueprintScope) {
      lastBlueprintScope = scope;
      lastBlueprintRevision = "";
      lastRevisionAwaiting = false;
      reviewInstance++;
      setRevisionChangedAtReview(false);
    }
    if (!approval) setRevisionChangedAtReview(false);
    if (!revision) return;
    const revisionChanged = Boolean(lastBlueprintRevision && revision !== lastBlueprintRevision);
    // Changes during approval require a fresh decision.
    if (revisionChanged && approval && lastRevisionAwaiting) {
      setRevisionChangedAtReview(true);
    }
    lastBlueprintRevision = revision;
    lastRevisionAwaiting = approval;
  }, false));

  // Show each approval revision once its path is ready.
  createEffect(() => {
    const run = blueprintRun();
    const runId = run?.id?.trim();
    if (!runId || !awaitingApproval() || !selectedBlueprintPath()) return;
    return blueprintWorkspaceOfferKey(runId, run?.ui?.plan_revision_at);
  }, key => untrack(() => {
    if (!key || blueprintWorkspaceOffered(key)) return;
    markBlueprintWorkspaceOffered(key);
    if (!reviewOpen()) openReview({ view: "preview" });
  }, false));

  // Run events replace the run object; only a scope change refetches.
  let fetchedScope = "";
  createEffect(() => {
    const blueprintPath = activeBlueprintPath();
    const scope = blueprintPath && getLycaonClient() && blueprintRun() ? blueprintKey(blueprintPath) : "";
    return { scope, blueprintPath };
  }, ({ scope, blueprintPath }) => untrack(() => {
    if (scope === fetchedScope) return;
    fetchedScope = scope;
    if (blueprintPath && scope) fetchBlueprint(blueprintPath);
  }, false));

  const bindBlueprintPath = (blueprintPath: string) => {
    const id = blueprintPath.trim();
    if (id) setBoundBlueprintPath(id);
  };

  const blueprintWarningFor = (blueprintPath: string) =>
    activeBlueprintPath() === blueprintPath.trim() ? warning() : null;

  const finishReview = (reopenDrawer: boolean) => {
    reviewInstance++;
    setReviewOpen(false);
    setReviewView("preview");
    setReturnToDrawerOnEditEnd(false);
    if (reopenDrawer) {
      deps.setWorkflowsOpen(true);
    }
  };

  const openReview = (opts?: { blueprintPath?: string; view?: BlueprintReviewView }) => {
    reviewInstance++;
    if (opts?.blueprintPath?.trim()) setBoundBlueprintPath(opts.blueprintPath.trim());
    const returnToDrawer = deps.workflowsOpen() && !awaitingApproval();
    setError(null);
    setReturnToDrawerOnEditEnd(returnToDrawer);
    if (returnToDrawer) {
      deps.setWorkflowsOpen(false);
    }
    setReviewView(opts?.view ?? "preview");
    setReviewOpen(true);
  };

  const closeReview = (expectedInstance?: number) => {
    if (expectedInstance !== undefined && expectedInstance !== reviewInstance) return;
    finishReview(returnToDrawerOnEditEnd());
  };

  const openInFiles = () => {
    if (!selectedBlueprintPath()) return;
    finishReview(false);
    setFilesTreeCollapsed(true);
    deps.onOpenFiles();
  };

  const setDocumentSession = (session: ProjectFileDocumentSession | null) => {
    documentSession = session;
  };

  const documentBufferKey = () => {
    const path = selectedBlueprintPath();
    const project = deps.projects.find((entry) => entry.id === projectId());
    const root =
      project?.roots.find((entry) => entry.is_primary) ?? project?.roots[0];
    return path && root ? fileBufferKey(root.id, path) : null;
  };

  // Host actions save the pinned Files draft first without retrying failed saves.
  const flushPendingEdits = async (pinned?: {
    projectId: string;
    sessionId: string;
    bufferKey: FileBufferKey | null;
  }): Promise<{ ok: boolean; savedContent: string | null }> => {
    setError(null);
    const targetProjectId = pinned?.projectId ?? projectId();
    const targetSessionId = pinned?.sessionId ?? deps.sessionId();
    const targetKey = pinned ? pinned.bufferKey : documentBufferKey();
    const targetSession = documentSession;
    const refreshSavedBlueprint = () => {
      const savedPath = activeBlueprintPath();
      if (savedPath && projectId() === targetProjectId) {
        fetchBlueprint(savedPath, targetProjectId);
      }
    };
    if (targetSession) {
      const saved = await targetSession.save();
      if (!saved) return { ok: false, savedContent: null };
      if (
        projectId() !== targetProjectId ||
        deps.sessionId() !== targetSessionId ||
        documentBufferKey() !== targetKey
      ) {
        return { ok: false, savedContent: null };
      }
      refreshSavedBlueprint();
      return { ok: true, savedContent: readBufferBaseContent(targetProjectId, targetKey) };
    }
    if (!targetKey || !projectFilesState(targetProjectId).byKey[targetKey]?.dirty) {
      return { ok: true, savedContent: null };
    }
    const result = await saveProjectFileDocument({
      client: deps.clientOrThrow(),
      projectId: targetProjectId,
      key: targetKey,
      sessionId: targetSessionId,
    });
    if (result.status === "saved") {
      refreshSavedBlueprint();
      return { ok: true, savedContent: readBufferBaseContent(targetProjectId, targetKey) };
    }
    if (result.status === "clean") {
      return { ok: true, savedContent: null };
    }
    // The error belongs to the document it was saved for, not to a review opened since.
    if (
      projectId() === targetProjectId &&
      deps.sessionId() === targetSessionId &&
      documentBufferKey() === targetKey
    ) {
      setError(result.message);
    }
    return { ok: false, savedContent: null };
  };

  const approve = (blueprintPath?: string, options?: { reviewedContent?: string | null }) =>
    deps.withWorkflow(async () => {
      if (blueprintPath?.trim()) setBoundBlueprintPath(blueprintPath.trim());
      const clickedSessionId = deps.sessionId();
      const clickedProjectId = projectId();
      const clickedProjectDir = deps.projectDir();
      const clickedPath = activeBlueprintPath();
      if (!clickedSessionId || !clickedPath || !canApprove()) return;
      const clickedRun = deps.catalogRun();
      if (!clickedRun?.id || !clickedRun.revision) {
        throw new Error("The workflow changed. Review it and try again.");
      }
      const clickedRunId = clickedRun.id;
      const clickedRevision = clickedRun.revision;
      const clickedReviewInstance = reviewInstance;
      const clickedKey = blueprintKeyForProject(clickedProjectId, clickedPath);
      const clickedBufferKey = documentBufferKey();
      const openBuffer = clickedBufferKey
        ? projectFilesState(clickedProjectId).byKey[clickedBufferKey]
        : undefined;
      const hasExplicitReviewedContent = Boolean(options && "reviewedContent" in options);
      const decision = hasExplicitReviewedContent
        ? inlineApprovalDecisionFor(clickedPath)
        : reviewApprovalDecision();
      if (!decision.allowed) {
        if (
          decision.reason === "unsaved_draft" ||
          decision.reason === "stale" ||
          decision.reason === "tasks_error" ||
          decision.reason === "tasks_missing" ||
          decision.reason === "no_document"
        ) {
          throw new Error(decision.message);
        }
        return;
      }
      const currentReview = () => !hasExplicitReviewedContent || (
        blueprintPath?.trim() === clickedPath &&
        inlineApprovalFor(clickedPath) === "ready" &&
        options?.reviewedContent === blueprintContentFor(clickedPath)
      );
      if (!currentReview()) return;
      const cachedBlueprint = reads().get(clickedKey)?.value ?? null;

      // Pin the exact bytes shown by the acting surface before any async work.
      let displayedContent: string | null;
      if (hasExplicitReviewedContent) {
        displayedContent = options?.reviewedContent ?? null;
      } else if (reviewOpen()) {
        if (!openBuffer) {
          throw new Error("The blueprint file is unavailable.");
        }
        displayedContent = readBufferBaseContent(clickedProjectId, clickedBufferKey);
      } else {
        displayedContent = cachedBlueprint?.content ?? null;
      }

      const isSameScope = () => {
        const currentRun = deps.catalogRun();
        return (
          deps.sessionId() === clickedSessionId &&
          projectId() === clickedProjectId &&
          activeBlueprintPath() === clickedPath &&
          currentRun?.id === clickedRunId &&
          currentRun?.revision === clickedRevision &&
          reviewInstance === clickedReviewInstance &&
          currentReview()
        );
      };

      setError(null);
      if (displayedContent == null || (cachedBlueprint && displayedContent !== cachedBlueprint.content)) {
        fetchBlueprint(clickedPath, clickedProjectId);
        throw new Error("The blueprint changed. Review it and approve again.");
      }

      const client = deps.clientOrThrow();
      const blueprintId =
        cachedBlueprint?.id ?? (await blueprintIdAtPath(client, clickedProjectId, clickedPath));
      const contentDigest = await sha256Hex(displayedContent);
      // Verify scope and clean buffer state again after asynchronous hashing and before posting.
      if (!isSameScope()) return;
      if (!hasExplicitReviewedContent) {
        const latestBuffer = clickedBufferKey
          ? projectFilesState(clickedProjectId).byKey[clickedBufferKey]
          : undefined;
        if (latestBuffer?.dirty) {
          throw new Error(BLUEPRINT_TASKS_UNSAVED_MESSAGE);
        }
        const currentBase = readBufferBaseContent(clickedProjectId, clickedBufferKey);
        if (currentBase != null && currentBase !== displayedContent) {
          fetchBlueprint(clickedPath, clickedProjectId);
          throw new Error("The blueprint changed. Review it and approve again.");
        }
      }

      try {
        await client.approveBlueprint(clickedProjectId, blueprintId, {
          workflow_run_id: clickedRunId,
          expected_revision: clickedRevision,
          content_digest: contentDigest,
        });
      } catch (err) {
        await rethrowRevisionConflict(
          err,
          "The blueprint changed. Review it and approve again.",
          {
            sessionId: clickedSessionId,
            projectId: clickedProjectId,
            projectDir: clickedProjectDir,
            runId: clickedRunId,
            blueprintPath: clickedPath,
            refreshBlueprint: true,
          },
        );
        return;
      }
      if (
        reviewInstance === clickedReviewInstance &&
        deps.sessionId() === clickedSessionId &&
        projectId() === clickedProjectId &&
        deps.catalogRun()?.id === clickedRunId
      ) {
        finishReview(false);
      }
      if (deps.sessionId() === clickedSessionId && projectId() === clickedProjectId) {
        await refreshWorkflowState(
          deps.appStore,
          deps.clientOrThrow(),
          clickedSessionId,
          clickedProjectDir,
          deps.projects,
        );
      }
    });

  // Ending the run leaves the blueprint file available for another run.
  const reject = () => {
    setError(null);
    finishReview(false);
    deps.exitWorkflow("Blueprint rejected at review");
  };

  const fireChoiceTransition = (transitionId: string) =>
    deps.withWorkflow(async () => {
      const clickedSessionId = deps.sessionId();
      const clickedProjectId = projectId();
      const clickedProjectDir = deps.projectDir();
      const clickedRun = deps.catalogRun();
      const clickedRunId = clickedRun?.id?.trim();
      const id = transitionId.trim();
      if (!clickedSessionId || !clickedRun || !clickedRunId || !id || !awaitingApproval()) return;
      const clickedRevision = clickedRun.revision;
      const clickedReviewInstance = reviewInstance;
      const clickedBufferKey = documentBufferKey();
      setError(null);
      const flushed = await flushPendingEdits({
        projectId: clickedProjectId,
        sessionId: clickedSessionId,
        bufferKey: clickedBufferKey,
      });
      if (!flushed.ok) return;
      const currentRun = deps.catalogRun();
      if (
        deps.sessionId() !== clickedSessionId ||
        projectId() !== clickedProjectId ||
        reviewInstance !== clickedReviewInstance ||
        !currentRun ||
        currentRun.id !== clickedRunId
      ) {
        return;
      }
      if (currentRun.revision !== clickedRevision) {
        throw new Error("The workflow changed. Review it and try again.");
      }
      try {
        await deps.clientOrThrow().fireWorkflowTransition(clickedRunId, id, {
          expected_revision: clickedRevision,
        });
      } catch (err) {
        await rethrowRevisionConflict(
          err,
          "The workflow changed. Review it and try again.",
          {
            sessionId: clickedSessionId,
            projectId: clickedProjectId,
            projectDir: clickedProjectDir,
            runId: clickedRunId,
          },
        );
        return;
      }
      if (
        reviewInstance === clickedReviewInstance &&
        deps.sessionId() === clickedSessionId &&
        projectId() === clickedProjectId &&
        deps.catalogRun()?.id === clickedRunId
      ) {
        finishReview(false);
      }
      if (deps.sessionId() === clickedSessionId && projectId() === clickedProjectId) {
        await refreshWorkflowState(
          deps.appStore,
          deps.clientOrThrow(),
          clickedSessionId,
          clickedProjectDir,
          deps.projects,
        );
      }
    });

  const scrollToBlueprintCard = () => {
    const card = document.querySelector<HTMLElement>('[data-testid="blueprint-card"]');
    const viewport = transcriptViewportForSession(deps.sessionId());
    if (card) viewport?.ensureVisible(card, { align: "center" });
    const body = card?.querySelector('[data-testid="blueprint-card-body"]');
    if (!body) {
      card
        ?.querySelector<HTMLButtonElement>('[data-testid="blueprint-card-toggle"]')
        ?.click();
    }
  };

  return {
    name,
    reviewOpen,
    reviewView,
    error,
    warning,
    activeBlueprintPath,
    selectedBlueprintPath,
    awaitingApproval,
    canApprove,
    choiceTransitions,
    blueprintChangedWarning,
    reject,
    composerPlaceholder,
    openReview,
    closeReview,
    reviewInstance: () => reviewInstance,
    openInFiles,
    setDocumentSession,
    savePendingEdits: async () => (await flushPendingEdits()).ok,
    approve,
    fireChoiceTransition,
    scrollToBlueprintCard,
    bindBlueprintPath,
    blueprintWarningFor,
    blueprintLoadingFor,
    inlineApprovalDecisionFor,
    inlineApprovalFor,
    retryBlueprint,
    blueprintTitleFor,
    blueprintContentFor,
    blueprintDisplayContentFor,
    blueprintTasksFor,
    blueprintTasksErrorFor,
    blueprintTasksMissingFor,
    reviewServerContent,
    reviewDisplayContent,
    reviewTasks,
    reviewTasksError,
    reviewTasksMissing,
    reviewTasksLoading,
    reviewTasksStale,
    reviewTasksStaleMessage,
    reviewApprovalDecision,
    reviewCanApprove,
  };
}
