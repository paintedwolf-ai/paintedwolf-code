import type { LycaonClient } from "../../api/client.ts";
import { beginSessionSnapshotRead, refreshSessionSnapshot } from "../../api/session-snapshot-refresh.ts";
import { appliedSessionRevision } from "../../api/session-event-revisions.ts";
import type { Message, Project, Session, SessionMode } from "../../api/types.ts";
import { isEnterableSessionStatus } from "../../api/session-status.generated.ts";
import {
  noticeReporterFor,
  onSessionEvent,
  resumeProjectEventsAfter,
} from "../../platform/connection/app-connection.ts";
import { beginContinuationSnapshotFetch } from "../../notices/continuation-notices.ts";
import { sessionScope } from "../../notices/notice-scope.ts";
import { DEFAULT_SESSION_TITLE } from "../../../shared/app-state-types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { RecentsStore } from "../../store/recents-store.ts";
import type { ProjectsStore } from "../../store/projects-store.ts";
import {
  applySessionChatSnapshot,
  getSessionChatCache,
  rememberSessionChatFromStore,
  dropSessionChatCache,
} from "./session-chat-cache.ts";
import type { SessionChatScope } from "./session-chat-snapshot.ts";
import { reconcileActiveScope } from "./session-reconcile.ts";
import { isExitSlashCommand } from "../composer/composer-rules.ts";
import { refreshBoard, refreshSessionWorkers } from "../actions/board-actions.ts";
import {
  exitActiveWorkflow,
  refreshWorkflowState,
} from "../workflow/workflow-actions.ts";
import { applySessionTranscriptSnapshot } from "./session-transcript-hydrate.ts";
import {
  applySessionBootstrapAuxiliaryChrome,
  applySessionBootstrapWithReplay,
} from "./session-chrome.ts";
import { cancelPromptSubmissions, reservePromptSubmission } from "../send/prompt-submission-order.ts";
import {
  finishInFlightPrompt,
  hasPromptArrived,
  isClearPromptRefusal,
  retainPromptRetry,
  sendPromptWithReceiptRetry,
  takeRetainedPromptRetry,
  trackInFlightPrompt,
} from "../send/prompt-receipt-retry.ts";
import { beginSessionModeAdmission } from "./session-mode-state.ts";
import { pendingPromptKind } from "../send/pending-sends.ts";
import { PROMPT_REFERENCE_KIND, SESSION_STATUS } from "../../api/vocab.generated.ts";

/** Large snapshots yield a frame before hydration. */
const LARGE_TRANSCRIPT_CHARS = 96_000;

function transcriptCharEstimate(messages: readonly Message[]): number {
  let n = 0;
  for (const m of messages) {
    n += m.content.length;
  }
  return n;
}

async function yieldUiThreadIfNeeded(messages: readonly Message[]): Promise<void> {
  if (transcriptCharEstimate(messages) < LARGE_TRANSCRIPT_CHARS) return;
  await new Promise<void>((resolve) => {
    requestAnimationFrame(() => resolve());
  });
}

async function refreshSessionStatusAfterPrompt(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
): Promise<void> {
  try {
    await refreshSessionSnapshot(appStore, client, sessionId);
  } catch {
    /* Status refresh is optional. */
  }
}

/** Recents rows update in memory at once; their disk write never gates the chat. */
function registerRecentTitle(recents: RecentsStore, session: Session): void {
  const title = session.title?.trim();
  if (!title) return;
  void recents
    .registerSession({ projectId: session.project_id, sessionId: session.id, title })
    .catch(() => undefined);
}

export async function recordCreatedSessionInRecents(
  recents: RecentsStore,
  scope: { projectId: string; sessionId: string },
): Promise<void> {
  await recents.recordSessionActivity({
    projectId: scope.projectId,
    sessionId: scope.sessionId,
    title: DEFAULT_SESSION_TITLE,
  });
}

export async function createSessionForProject(
  client: LycaonClient,
  projectId: string,
  mode?: SessionMode,
): Promise<Session> {
  return client.createSession({
    ...(mode && { mode }),
    posture: "build",
    project_id: projectId,
  });
}

export function bindCreatedSession(appStore: AppStore, session: Session): void {
  appStore.actions.setCurrentSession(session);
  appStore.actions.installTranscriptBaseline(session.id, [], 0);
}

type MergeCreatedSessionBootstrapOpts = {
  /** Preserve newer live session fields when an event or applied read superseded the snapshot. */
  preserveLive?: boolean;
};

/** Keep live prompt state when applying a bootstrap snapshot. */
export function mergeCreatedSessionBootstrap(
  live: Session,
  bootstrap: Session,
  opts?: MergeCreatedSessionBootstrapOpts,
): Session {
  if (live.id.trim() !== bootstrap.id.trim()) return bootstrap;
  const preserveLive = opts?.preserveLive === true;
  // Never strand a non-enterable preparing session when the bootstrap carries an enterable status.
  const keepLiveStatus =
    preserveLive && isEnterableSessionStatus(live.status);
  const status = keepLiveStatus
    ? live.status
    : isEnterableSessionStatus(bootstrap.status)
      ? bootstrap.status
      : live.status;
  if (!preserveLive) {
    return {
      ...bootstrap,
      status,
      title: bootstrap.title?.trim() ? bootstrap.title : live.title,
      ui: bootstrap.ui ?? live.ui,
    };
  }
  return {
    ...bootstrap,
    status,
    prompt_pending: keepLiveStatus ? live.prompt_pending : bootstrap.prompt_pending,
    title: live.title?.trim() ? live.title : bootstrap.title,
    ui: live.ui ?? bootstrap.ui,
    current_turn:
      typeof live.current_turn === "number" ? live.current_turn : bootstrap.current_turn,
    untrusted_content:
      typeof live.untrusted_content === "boolean"
        ? live.untrusted_content
        : bootstrap.untrusted_content,
    mode: live.mode ?? bootstrap.mode,
    started: typeof live.started === "boolean" ? live.started : bootstrap.started,
    archived_at: live.archived_at !== undefined ? live.archived_at : bootstrap.archived_at,
    updated_at: live.updated_at || bootstrap.updated_at,
  };
}

type EnrichCreatedSessionOpts = {
  projectId: string;
  shouldApply?: () => boolean;
};

export async function enrichCreatedSession(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projects: readonly Project[],
  opts: EnrichCreatedSessionOpts,
  recents?: RecentsStore,
): Promise<void> {
  const sid = sessionId.trim();
  if (!sid) return;
  const projectId = opts.projectId.trim();
  const scope: SessionChatScope | null =
    projectId && sid ? { projectId, sessionId: sid } : null;
  const shouldApply = opts.shouldApply ?? (() => true);
  let epoch = appStore.state.sessionViewEpoch;
  const isCurrent = () => appStore.state.sessionViewEpoch === epoch && shouldApply();

  // Start created sessions from an empty cache.
  if (scope) dropSessionChatCache(scope);

  const snapshotRead = beginSessionSnapshotRead(appStore, sid);
  const initialTurnClock = appStore.state.turnClock;
  const canApply = () => snapshotRead.isSameBackend() && isCurrent();
  const matchesCurrentSession = () => {
    const current = appStore.state.currentSession;
    return !current || current.id.trim() === sid;
  };
  try {
    const continuationFetch = beginContinuationSnapshotFetch(sid);
    let bootstrap;
    try {
      bootstrap = await client.getSessionBootstrap(sid);
    } catch (err) {
      continuationFetch.finish();
      throw err;
    }
    if (!canApply() || !matchesCurrentSession()) {
      continuationFetch.finish();
      return;
    }

    const live = appStore.state.currentSession;
    const session = bootstrap.session;
    const preserveLive = snapshotRead.hasAppliedUpdate();
    const installedSession =
      live?.id?.trim() === session.id.trim()
        ? mergeCreatedSessionBootstrap(live, session, { preserveLive })
        : session;
    const liveTurnClock = appStore.state.turnClock;
    const effectiveBootstrap =
      liveTurnClock &&
      liveTurnClock.session_id.trim() === sid &&
      (preserveLive || liveTurnClock !== initialTurnClock)
        ? { ...bootstrap, turn_clock: liveTurnClock }
        : bootstrap;
    await applySessionBootstrapWithReplay(appStore, effectiveBootstrap, {
      session: installedSession,
      continuationFetch,
      resumeAfter: resumeProjectEventsAfter,
      hydrate: async (nextEpoch) => {
        epoch = nextEpoch;
        if (recents) registerRecentTitle(recents, installedSession);
        const { transcript } = bootstrap;
        const projectDir = installedSession.workspace_path?.trim() ?? "";
        await yieldUiThreadIfNeeded(transcript.messages);
        if (!canApply() || !matchesCurrentSession()) return;
        await applySessionTranscriptSnapshot(
          appStore,
          client,
          sid,
          projectDir,
          transcript,
          projects,
        );
        if (!canApply() || !matchesCurrentSession()) return;
        const currentAfterTranscript = appStore.state.currentSession;
        const auxiliarySession =
          currentAfterTranscript?.id?.trim() === sid
            ? currentAfterTranscript
            : installedSession;
        applySessionBootstrapAuxiliaryChrome(
          appStore,
          bootstrap,
          auxiliarySession,
        );
        if (scope) rememberSessionChatFromStore(appStore, scope);
      },
    });
  } finally {
    snapshotRead.finish();
  }
}

const DEFAULT_PROMPTABLE_TIMEOUT_MS = 60_000;
const PROMPTABLE_POLL_MS = 250;

type WaitForSessionPromptableOpts = {
  /** Cancel when navigation replaces this session. */
  shouldApply?: () => boolean;
  timeoutMs?: number;
};

export async function waitForSessionPromptable(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  opts?: WaitForSessionPromptableOpts,
): Promise<void> {
  const sid = sessionId.trim();
  if (!sid) {
    throw new Error("Session is not ready.");
  }
  const shouldApply = opts?.shouldApply ?? (() => true);
  const timeoutMs = opts?.timeoutMs ?? DEFAULT_PROMPTABLE_TIMEOUT_MS;

  const phase = (): "missing" | "preparing" | "error" | "ready" => {
    const session = appStore.state.currentSession;
    if (!session || session.id.trim() !== sid) return "missing";
    if (session.status === SESSION_STATUS.PREPARING) return "preparing";
    if (session.status === SESSION_STATUS.ERROR) return "error";
    return "ready";
  };

  if (phase() === "ready") return;
  if (phase() === "error") {
    throw new Error("Session failed to open.");
  }

  await new Promise<void>((resolve, reject) => {
    const started = Date.now();
    let settled = false;
    const finish = (err?: Error) => {
      if (settled) return;
      settled = true;
      globalThis.clearInterval(poll);
      unsub();
      if (err) reject(err);
      else resolve();
    };
    const check = () => {
      if (!shouldApply()) {
        finish(new Error("Chat was replaced before it finished opening."));
        return;
      }
      const state = phase();
      if (state === "ready") {
        finish();
        return;
      }
      if (state === "error") {
        finish(new Error("Session failed to open."));
        return;
      }
      if (Date.now() - started >= timeoutMs) {
        finish(new Error("Timed out waiting for chat to open."));
      }
    };
    const unsub = onSessionEvent((ev) => {
      if (ev.id.trim() === sid) check();
    });
    let refreshInFlight = false;
    const poll = globalThis.setInterval(() => {
      check();
      if (settled || refreshInFlight) return;
      refreshInFlight = true;
      void refreshSessionSnapshot(appStore, client, sid, () => !settled && shouldApply())
        .then(check)
        .catch(check)
        .finally(() => { refreshInFlight = false; });
    }, PROMPTABLE_POLL_MS);
    check();
  });
}

export async function refreshCreatedSessionBoard(
  appStore: AppStore,
  client: LycaonClient,
  projects: ProjectsStore,
  projectDir: string,
  sessionId: string,
): Promise<void> {
	const epoch = appStore.state.sessionViewEpoch;
  try {
    await projects.refresh(client);
  } catch {
    /* Project refresh is optional. */
  }
  const list = projects.state.projects;
  if (appStore.state.sessionViewEpoch !== epoch || appStore.state.currentSession?.id !== sessionId) return;
  await refreshBoard(appStore, client, projectDir, list, sessionId, {
    includeGit: true,
  }).catch(() => undefined);
}

type ResumeChatSessionOpts = {
  projectId?: string;
  /** Drop store writes when a newer navigation superseded this hydrate. */
  shouldApply?: () => boolean;
  /** Aborts the bootstrap read when a newer navigation supersedes this one. */
  signal?: AbortSignal;
};

/** Hydration leaves foreground navigation to the caller. */
export async function resumeChatSession(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projects: readonly Project[],
  recents?: RecentsStore,
  opts?: ResumeChatSessionOpts,
): Promise<void> {
  const sid = sessionId.trim();
  const projectId =
    opts?.projectId?.trim() ?? appStore.state.currentSession?.project_id?.trim();
  const scope: SessionChatScope | null =
    projectId && sid ? { projectId, sessionId: sid } : null;
  const shouldApply = opts?.shouldApply ?? (() => true);
  const cached = scope ? getSessionChatCache(scope) : undefined;

  if (cached) {
    if (!shouldApply()) return;
    if (opts?.projectId?.trim() && cached.session.project_id?.trim() !== opts.projectId.trim()) {
      if (scope) dropSessionChatCache(scope);
    } else if (
      applySessionChatSnapshot(appStore, cached) &&
      appStore.state.currentSession?.id?.trim() === sid
    ) {
      // Cached data retains the requested session identity.
      if (recents) registerRecentTitle(recents, cached.session);
      const reconciled = await reconcileActiveScope(appStore, client, projects, {
        resumeVisible: true,
        fromSessionSwitch: true,
        shouldApply,
        signal: opts?.signal,
      });
      if (reconciled === undefined || !shouldApply()) return;
      if (scope) rememberSessionChatFromStore(appStore, scope);
      return;
    } else if (scope) {
      dropSessionChatCache(scope);
    }
  }

  let epoch = appStore.state.sessionViewEpoch;
  const isCurrent = () => appStore.state.sessionViewEpoch === epoch && shouldApply();
  const continuationFetch = beginContinuationSnapshotFetch(sid);
  let bootstrap;
  try {
    bootstrap = await client.getSessionBootstrap(sid, { signal: opts?.signal });
    const { session } = bootstrap;
    if (!isCurrent()) {
      continuationFetch.finish();
      return;
    }
    const actualSessionId = session.id?.trim();
    if (actualSessionId && actualSessionId !== sid) {
      throw new Error(`bootstrap returned session ${actualSessionId}, expected ${sid}`);
    }
    const expectedProjectId = opts?.projectId?.trim();
    const actualProjectId = session.project_id?.trim();
    if (expectedProjectId && actualProjectId && actualProjectId !== expectedProjectId) {
      throw new Error(`session ${sid} belongs to project ${actualProjectId}, expected ${expectedProjectId}`);
    }
  } catch (err) {
    continuationFetch.finish();
    throw err;
  }
  const { session, transcript } = bootstrap;
  await applySessionBootstrapWithReplay(appStore, bootstrap, {
    session,
    continuationFetch,
    resumeAfter: resumeProjectEventsAfter,
    hydrate: async (nextEpoch) => {
      epoch = nextEpoch;
      const projectDir = session.workspace_path?.trim() ?? "";
      // Registration preserves recent ordering.
      if (recents) registerRecentTitle(recents, session);
      await yieldUiThreadIfNeeded(transcript.messages);
      if (!isCurrent()) return;
      await applySessionTranscriptSnapshot(
        appStore,
        client,
        sessionId,
        projectDir,
        transcript,
        projects,
      );
      if (!isCurrent()) return;
      applySessionBootstrapAuxiliaryChrome(appStore, bootstrap);
      if (scope) rememberSessionChatFromStore(appStore, scope);
    },
  });
}

type SendChatPromptOpts = {
  mode?: SessionMode;
  recoveryContinuationId?: string;
  recovery?: import("../../api/types.ts").PromptRecovery;
  /** Fires after the pending submission is visible, before any network wait. */
  onPendingSend?: (destination: "transcript" | "queue") => void;
  attachmentLabels?: readonly string[];
  shouldSend?: (client: LycaonClient) => boolean;
};

export type PromptSubmissionOutcome =
  | { kind: "accepted"; sessionId: string; operationId: string; messageId: string }
  | { kind: "rejected"; sessionId: string; operationId: string; reason: string };

type CapturedPromptSubmission = {
  sessionId: string;
  operationId: string;
  outcome: Promise<PromptSubmissionOutcome>;
};

type SubmissionListener = (submission: CapturedPromptSubmission) => void;

let currentSubmissionListener: SubmissionListener | null = null;

/**
 * Captures prompt submissions started synchronously during `run`.
 * Restores any enclosing scope on exit so nested calls do not interfere.
 */
export function capturePromptSubmissions<T>(run: () => T): {
  result: T;
  submissions: CapturedPromptSubmission[];
} {
  const submissions: CapturedPromptSubmission[] = [];
  const previous = currentSubmissionListener;
  currentSubmissionListener = (entry) => {
    submissions.push(entry);
    previous?.(entry);
  };
  try {
    const result = run();
    return { result, submissions };
  } finally {
    currentSubmissionListener = previous;
  }
}

/** Resolves the client once pre-send work is done; runs after pending display. */
export type PrepareChatSend = () => Promise<LycaonClient>;

export async function sendChatPrompt(
  appStore: AppStore,
  recents: RecentsStore,
  prepareSend: PrepareChatSend,
  sessionId: string,
  projectId: string,
  projectDir: string,
  projects: readonly Project[],
  text: string,
  attachments?: import("../../api/types.ts").PromptAttachmentPart[],
  references?: import("../../api/types.ts").PromptReferencePart[],
  secrets?: import("../../api/types.ts").PromptSecretReferencePart[],
  opts?: SendChatPromptOpts,
): Promise<{ consumed: "text-only" } | void> {
  const trimmed = text.trim();
  const attachmentParts = attachments?.filter((a) => a.blob_id?.trim()) ?? [];
  const referenceParts =
    references?.filter((r) => {
      if (!r.kind || !r.project_id?.trim()) return false;
      if (r.kind === PROMPT_REFERENCE_KIND.PATH_FILE || r.kind === PROMPT_REFERENCE_KIND.PATH_FOLDER) {
        return Boolean(r.root_id?.trim() && r.path?.trim());
      }
      if (r.kind === PROMPT_REFERENCE_KIND.EXTERNAL_FILE || r.kind === PROMPT_REFERENCE_KIND.EXTERNAL_FOLDER) return Boolean(r.path?.trim());
      if (r.kind === PROMPT_REFERENCE_KIND.ARTIFACT) return Boolean(r.artifact_id?.trim());
      if (r.kind === PROMPT_REFERENCE_KIND.SEARCH_HIT) {
        return Boolean(r.session_id?.trim() && r.source_ref?.trim() && r.hit_kind?.trim());
      }
      return false;
    }) ?? [];
  const secretParts = secrets?.filter((part) => part.reference?.trim()) ?? [];
  const reporter = noticeReporterFor(sessionScope(projectId, sessionId));
  let backendRead: ReturnType<typeof beginSessionSnapshotRead> | undefined;
  const isSameBackend = () => backendRead?.isSameBackend() ?? false;
  const requirePreparedClient = (client: LycaonClient) => {
    if (opts?.shouldSend?.(client) === false) {
      throw new DOMException("Chat connection changed.", "AbortError");
    }
  };
  if (trimmed && isExitSlashCommand(trimmed)) {
    let exitClient: LycaonClient;
    try {
      exitClient = await prepareSend();
      requirePreparedClient(exitClient);
      backendRead = beginSessionSnapshotRead(appStore, sessionId);
      await exitActiveWorkflow(appStore, exitClient, sessionId, projectDir, projects, undefined, undefined, {
        onRefreshError: (err) => {
          if (isSameBackend()) reporter.reportError(err);
        },
      });
    } catch (err) {
      if ((!backendRead || isSameBackend()) && !(err instanceof DOMException && err.name === "AbortError")) reporter.reportError(err);
      throw err;
    } finally {
      backendRead?.finish();
    }
    return { consumed: "text-only" };
  }

  const draftContent = {
    text: trimmed,
    attachments: attachmentParts.length > 0 ? attachmentParts : undefined,
    references: referenceParts.length > 0 ? referenceParts : undefined,
    secrets: secretParts.length > 0 ? secretParts : undefined,
  };
  const draftFingerprint = JSON.stringify(draftContent);
  // Compare only what the person authored; mode is preserved on the kept request.
  const promptFingerprint = JSON.stringify({
    ...draftContent,
    recovery: opts?.recovery,
    recovery_continuation_id: opts?.recoveryContinuationId,
  });
  const retainedRetry = takeRetainedPromptRetry(appStore, sessionId, promptFingerprint);
  const reused = Boolean(retainedRetry);
  const admission = beginSessionModeAdmission(
    appStore,
    sessionId,
    retainedRetry ? retainedRetry.request.mode : opts?.mode,
  );
  const promptRequest = retainedRetry
    ? retainedRetry.request
    : {
      operation_id: crypto.randomUUID(),
      ...(admission.mode && { mode: admission.mode }),
      recovery: opts?.recovery,
      recovery_continuation_id: opts?.recoveryContinuationId,
      ...draftContent,
    };
  // The host echoes the operation id as the user message id.
  const operationId = promptRequest.operation_id;
  trackInFlightPrompt(appStore, sessionId, operationId);
  let settleObserved: ((outcome: PromptSubmissionOutcome) => void) | null = null;
  if (currentSubmissionListener) {
    let settled = false;
    let resolveOutcome!: (outcome: PromptSubmissionOutcome) => void;
    const outcome = new Promise<PromptSubmissionOutcome>((resolve) => {
      resolveOutcome = resolve;
    });
    settleObserved = (result) => {
      if (settled) return;
      settled = true;
      resolveOutcome(result);
    };
    currentSubmissionListener({ sessionId, operationId, outcome });
  }
  const kind = pendingPromptKind(appStore, sessionId);
  appStore.actions.addPendingSend(sessionId, {
    kind,
    operationId,
    text: trimmed,
    attachmentLabels:
      opts?.attachmentLabels && opts.attachmentLabels.length > 0
        ? opts.attachmentLabels
        : undefined,
    state: "sending",
  });
  const submission = reservePromptSubmission(appStore, sessionId);
  const checkPendingSubmission = (): "ready" | "arrived" => {
    if (hasPromptArrived(appStore, sessionId, operationId)) return "arrived";
    if (submission.canceled() || !appStore.state.pendingSends[sessionId]?.some(
      (entry) => entry.operationId === operationId,
    )) throw new DOMException("Prompt was canceled before submission.", "AbortError");
    return "ready";
  };

  let client: LycaonClient | undefined;
  let reachedSendPrompt = false;
  let definiteHostOutcome = false;
  const completeAsArrived = () => {
    admission.confirm();
    appStore.actions.removePendingSends(sessionId, [operationId]);
    if (isSameBackend()) appStore.actions.releasePromptSubmission(sessionId, operationId);
    settleObserved?.({
      kind: "accepted",
      sessionId,
      operationId,
      messageId: operationId,
    });
    if (client && isSameBackend()) {
      void refreshWorkflowState(appStore, client, sessionId, projectDir, projects).catch(
        () => undefined,
      );
    }
  };
  try {
    opts?.onPendingSend?.(kind === "queued_prompt" ? "queue" : "transcript");
    await submission.ready;
    if (checkPendingSubmission() === "arrived") {
      completeAsArrived();
      return;
    }
    client = await prepareSend();
    requirePreparedClient(client);
    backendRead = beginSessionSnapshotRead(appStore, sessionId);
    await waitForSessionPromptable(appStore, client, sessionId, {
      shouldApply: () => isSameBackend() && opts?.shouldSend?.(client!) !== false,
    });
    requirePreparedClient(client);
    if (checkPendingSubmission() === "arrived") {
      completeAsArrived();
      return;
    }
    if (!isSameBackend()) throw new DOMException("Backend connection changed.", "AbortError");
    appStore.actions.holdPromptSubmission(sessionId, operationId);

    // Recents persistence does not block prompts.
    void recents.recordSessionActivity({ projectId, sessionId }).catch(() => undefined);

    reachedSendPrompt = true;
    const accepted = await sendPromptWithReceiptRetry(
      () => client!.sendPrompt(sessionId, promptRequest),
      operationId,
      () =>
        isSameBackend() &&
        opts?.shouldSend?.(client!) !== false &&
        !hasPromptArrived(appStore, sessionId, operationId),
    );
    if (!isSameBackend()) {
      if (hasPromptArrived(appStore, sessionId, operationId)) {
        completeAsArrived();
        return;
      }
      retainPromptRetry(appStore, sessionId, {
        projectId,
        fingerprint: promptFingerprint,
        draftFingerprint,
        request: promptRequest,
      });
      appStore.actions.removePendingSends(sessionId, [operationId]);
      settleObserved?.({
        kind: "rejected",
        sessionId,
        operationId,
        reason: "Backend connection changed.",
      });
      return;
    }
    definiteHostOutcome = true;
    // A replayed terminal submission remains a failure.
    const retryHint = {
      queued: null,
      running: null,
      complete: null,
      failed: "This prompt failed. Review its recorded actions and recovery options in the chat.",
      interrupted:
        "This prompt was interrupted. Review its recorded actions before continuing.",
      canceled: "This prompt was canceled. Send it again to retry.",
    } as const satisfies Record<typeof accepted.status, string | null>;
    // A newer host can return an unfamiliar status. Wait for its session
    // revision instead of inventing a failure or releasing the hold.
    const failureHint = Object.hasOwn(retryHint, accepted.status) ? retryHint[accepted.status] : null;
    if (failureHint !== null) {
      throw new Error(failureHint);
    }
    admission.confirm();
    // Completed receipts require no admission hold.
    if (accepted.status === "complete") {
      appStore.actions.releasePromptSubmission(sessionId, operationId);
      if (reused) {
        appStore.actions.removePendingSends(sessionId, [operationId]);
        reporter.publish({ message: "This message had already arrived" });
        settleObserved?.({
          kind: "accepted",
          sessionId,
          operationId,
          messageId: accepted.message_id,
        });
        void refreshWorkflowState(appStore, client, sessionId, projectDir, projects).catch(
          () => undefined,
        );
        return;
      }
    } else {
      appStore.actions.admitPromptSubmission(
        sessionId,
        operationId,
        accepted.session_revision,
        appliedSessionRevision(appStore.actions, sessionId),
      );
    }
    // The echo may already have removed this entry.
    appStore.actions.patchPendingSend(sessionId, operationId, {
      state: "accepted",
    });
    settleObserved?.({
      kind: "accepted",
      sessionId,
      operationId,
      messageId: accepted.message_id,
    });
    void refreshWorkflowState(appStore, client, sessionId, projectDir, projects).catch(
      () => undefined,
    );
  } catch (err) {
    if (hasPromptArrived(appStore, sessionId, operationId)) {
      completeAsArrived();
      return;
    }
    if (
      (reachedSendPrompt && !definiteHostOutcome && !isClearPromptRefusal(err)) ||
      (!reachedSendPrompt && reused)
    ) {
      retainPromptRetry(appStore, sessionId, {
        projectId,
        fingerprint: promptFingerprint,
        draftFingerprint,
        request: promptRequest,
      });
    }
    settleObserved?.({
      kind: "rejected",
      sessionId,
      operationId,
      reason: err instanceof Error ? err.message : String(err),
    });
    appStore.actions.removePendingSends(sessionId, [operationId]);
    if (isSameBackend()) appStore.actions.releasePromptSubmission(sessionId, operationId);
    if ((!backendRead || isSameBackend()) && !(err instanceof DOMException && err.name === "AbortError")) {
      reporter.reportError(err);
    }
    throw err;
  } finally {
    finishInFlightPrompt(appStore, sessionId, operationId);
    settleObserved?.({
      kind: "rejected",
      sessionId,
      operationId,
      reason: "Prompt submission did not complete.",
    });
    if (isSameBackend()) {
      const remember = () => {
        if (isSameBackend()) rememberSessionChatFromStore(appStore, { projectId, sessionId });
      };
      if (client) void refreshSessionStatusAfterPrompt(appStore, client, sessionId).then(remember);
      else remember();
    }
    backendRead?.finish();
    submission.finish();
    admission.finish();
  }
}

/** Stop all work in the session tree. */
export async function stopChatActivity(
  appStore: AppStore,
  client: LycaonClient | null,
  sessionId: string,
  projectId: string,
  projectDir: string,
  projects: readonly Project[],
): Promise<void> {
  if (appStore.state.sessionActivity[sessionId]?.stopping) return;
  if (!client) {
    noticeReporterFor(sessionScope(projectId, sessionId)).reportError(
      new Error("Cannot stop this chat while the app is disconnected."),
    );
    return;
  }
  appStore.actions.setSessionStopping(sessionId, true);
  cancelPromptSubmissions(appStore, sessionId);
  const read = beginSessionSnapshotRead(appStore, sessionId);
  try {
    const session = await client.abortSession(sessionId);
    if (!read.isSameBackend()) return;
    const activityUnchanged = read.isUnchanged();
    if (read.isCurrent()) appStore.actions.mergeSession(session);
    if (activityUnchanged) {
      appStore.actions.clearSessionActivity(sessionId);
    } else {
      appStore.actions.setSessionStopping(sessionId, false);
    }
    await Promise.allSettled([
      refreshSessionWorkers(appStore, client, projectDir, projects, sessionId),
      refreshWorkflowState(appStore, client, sessionId, projectDir, projects),
    ]);
  } catch (err) {
    if (read.isSameBackend()) {
      appStore.actions.setSessionStopping(sessionId, false);
      noticeReporterFor(sessionScope(projectId, sessionId)).reportError(err);
    }
  } finally {
    read.finish();
  }
}
