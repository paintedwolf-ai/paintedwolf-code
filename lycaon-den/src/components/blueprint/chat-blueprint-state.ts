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

type BlueprintRead =
  | { status: "loading" | "failed"; value?: Blueprint }
  | { status: "ready"; value: Blueprint };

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
  inlineApprovalFor: (blueprintPath: string) => "ready" | "failed" | "blocked";
  retryBlueprint: (blueprintPath: string) => void;
  blueprintContentFor: (blueprintPath: string) => string | null;
  blueprintTasksFor: (blueprintPath: string) => readonly BlueprintTask[] | null;
  blueprintTasksErrorFor: (blueprintPath: string) => BlueprintTasksError | null;
  reviewTasks: Accessor<readonly BlueprintTask[] | null>;
  reviewTasksError: Accessor<BlueprintTasksError | null>;
  reviewTasksLoading: Accessor<boolean>;
  reviewTasksStale: Accessor<boolean>;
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
      blueprintPath?: string;
      refreshBlueprint?: boolean;
    },
  ): Promise<never> => {
    if (err instanceof LycaonApiError && isApiErrorCodeStaleReview(err.code)) {
      if (deps.sessionId() === context.sessionId && projectId() === context.projectId) {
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
      }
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
  const name = () => {
    const path = activeBlueprintPath();
    return path ? readFor(path)?.value?.title ?? null : null;
  };

  const blueprintContentFor = (path: string) => readFor(path)?.value?.content ?? null;

  const blueprintTasksFor = (path: string): readonly BlueprintTask[] | null => {
    const read = readFor(path);
    return read?.status === "ready" ? (read.value.tasks ?? null) : null;
  };

  const blueprintTasksErrorFor = (path: string): BlueprintTasksError | null => {
    const read = readFor(path);
    return read?.status === "ready" ? (read.value.tasks_error ?? null) : null;
  };

  // A cached preview stays visible during a refresh. Only a completed
  // read of the current plan can authorize approval from the transcript.
  const blueprintLoadingFor = (path: string) => {
    const read = readFor(path);
    return read?.status === "loading" && !read.value;
  };
  const inlineApprovalFor: ChatBlueprintState["inlineApprovalFor"] = (path) => {
    if (!canApprove() || activeBlueprintPath() !== path.trim()) return "blocked";
    const read = readFor(path);
    if (read?.status === "failed") return "failed";
    if (read?.status !== "ready" || !getLycaonClient()) return "blocked";
    if (read.value.tasks_error) return "blocked";
    return "ready";
  };

  const activeRead = () => {
    const path = activeBlueprintPath();
    return path ? readFor(path) : undefined;
  };
  const openReviewBuffer = () => {
    const key = documentBufferKey();
    return key ? projectFilesState(projectId()).byKey[key] : undefined;
  };
  const reviewTasksLoading = () => activeRead()?.status === "loading";
  const reviewTasksStale = () => {
    const read = activeRead();
    const buf = openReviewBuffer();
    if (!buf || buf.dirty || read?.status !== "ready") return false;
    const base = readBufferBaseContent(projectId(), documentBufferKey());
    return base !== null && base !== read.value.content;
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
  const reviewCanApprove = () => {
    if (!canApprove()) return false;
    const buf = openReviewBuffer();
    if (buf?.dirty) return true;
    const read = activeRead();
    if (read?.status !== "ready") return false;
    if (read.value.tasks_error) return false;
    if (reviewTasksStale()) return false;
    return true;
  };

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
    const cached = reads().get(key)?.value;
    const publish = (read: BlueprintRead) => {
      if (fetchSeq.get(key) === seq && getLycaonClient() === client) {
        setReads(prior => new Map(prior).set(key, read));
      }
    };
    publish({ status: "loading", value: cached });
    void blueprintAtPath(client, targetProjectId, blueprintPath).then(
      value => publish({ status: "ready", value }),
      () => publish({ status: "failed", value: cached }),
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
      path,
    };
  }, ({ scope, approval, revision, path }) => untrack(() => {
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
    // A revised blueprint replaces its text in place.
    if (revisionChanged && path) fetchBlueprint(path);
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
      return { ok: true, savedContent: readBufferBaseContent(targetProjectId, targetKey) };
    }
    if (result.status === "clean") {
      return { ok: true, savedContent: null };
    }
    setError(result.message);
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
      const hadDirtyBuffer = !hasExplicitReviewedContent && Boolean(openBuffer?.dirty);
      const deliberateDraftContent =
        hadDirtyBuffer && openBuffer
          ? (openBuffer.documentId
              ? editorReplica(openBuffer.documentId)?.history.state.doc.toString() ?? null
              : openBuffer.content.state === "source"
                ? openBuffer.content.text
                : null)
          : null;
      const currentReview = () => !hasExplicitReviewedContent || (
        blueprintPath?.trim() === clickedPath &&
        inlineApprovalFor(clickedPath) === "ready" &&
        options?.reviewedContent === blueprintContentFor(clickedPath)
      );
      if (!currentReview()) return;
      const cachedBlueprint = reads().get(clickedKey)?.value ?? null;
      if (!hadDirtyBuffer && cachedBlueprint?.tasks_error) {
        throw new Error(cachedBlueprint.tasks_error.message || cachedBlueprint.tasks_error.reason);
      }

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
      let savedContent: string | null = null;
      if (!hasExplicitReviewedContent) {
        const flushed = await flushPendingEdits({
          projectId: clickedProjectId,
          sessionId: clickedSessionId,
          bufferKey: clickedBufferKey,
        });
        if (!flushed.ok) return;
        savedContent = flushed.savedContent;
      }
      if (!isSameScope()) return;

      let approvedContent: string | null;
      if (hadDirtyBuffer) {
        approvedContent = deliberateDraftContent ?? savedContent;
        // If newer content replaced the buffer after save before continuation, refuse to approve it unseen.
        const currentBase = readBufferBaseContent(clickedProjectId, clickedBufferKey);
        if (approvedContent == null || (currentBase != null && currentBase !== approvedContent)) {
          fetchBlueprint(clickedPath, clickedProjectId);
          throw new Error("The blueprint changed. Review it and approve again.");
        }
      } else {
        approvedContent = displayedContent;
      }
      if (approvedContent == null) {
        fetchBlueprint(clickedPath, clickedProjectId);
        throw new Error("The blueprint changed. Review it and approve again.");
      }

      const client = deps.clientOrThrow();
      const blueprintId =
        cachedBlueprint?.id ?? (await blueprintIdAtPath(client, clickedProjectId, clickedPath));
      const contentDigest = await sha256Hex(approvedContent);
      // Verify scope again after asynchronous hashing and before posting.
      if (!isSameScope()) return;
      if (hadDirtyBuffer) {
        const currentBase = readBufferBaseContent(clickedProjectId, clickedBufferKey);
        if (currentBase != null && currentBase !== approvedContent) {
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
            blueprintPath: clickedPath,
            refreshBlueprint: true,
          },
        );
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
          },
        );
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
    inlineApprovalFor,
    retryBlueprint,
    blueprintContentFor,
    blueprintTasksFor,
    blueprintTasksErrorFor,
    reviewTasks,
    reviewTasksError,
    reviewTasksLoading,
    reviewTasksStale,
    reviewCanApprove,
  };
}
