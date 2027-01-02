import { createEffect, createSignal, untrack } from "solid-js";
import type { RecentSession } from "../../../shared/app-state-types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { pendingCheckpointsForSession, sessionWorkers } from "../../chat/actions/chat-actions.ts";
import { reviewPendingApproval } from "../../chat/checkpoint/approval-review.ts";
import { isSessionNotFoundError } from "../../chat/session/session-not-found.ts";
import { revealChicklet } from "../../chat/transcript/presentation/transcript-reveal.ts";
import type {
  TranscriptRevealAnchor,
  TranscriptRevealTarget,
} from "../../chat/transcript/presentation/transcript-reveal-target.ts";
import { flushWorkerTranscriptCoalesce } from "../../chat/worker/worker-transcript-coalesce.ts";
import { latestWorkerForChildSession } from "../../chat/worker/worker-transcript.ts";
import {
  findSessionWorker,
  workerJobRef,
  type OpenWorkerOptions,
  type WorkerDrawerFocus,
} from "../../chat/worker/workers-model.ts";
import { APP_SCOPE, sessionScope } from "../../notices/notice-scope.ts";
import { getLycaonClient, noticeReporterFor } from "../../platform/connection/app-connection.ts";
import { scrollportMotionContaining } from "../../platform/scrolling/scrollport-motion.ts";
import type { SessionNavigation } from "./session-navigation.ts";
import type { ShellPaneVisibility } from "./shell-pane-visibility.ts";
import type { ShellScope } from "./shell-scope.ts";
import type { ShellSearchNavigation } from "./shell-search-navigation.ts";

type SessionDrawerDependencies = Pick<ShellScope, "appStore" | "recents" | "activeChat">
  & Pick<ShellPaneVisibility, "revealConversation"> & Pick<SessionNavigation, "resumeSession">
  & Pick<ShellSearchNavigation, "navigateFromSearch" | "revealFromSearch">;

/** What the session drawer shows. */
export type SessionDrawerContent = "worklog" | "worker";

export type ShellSessionDrawer = ReturnType<typeof createShellSessionDrawer>;

function drawerFocusFromOptions(opts?: OpenWorkerOptions): WorkerDrawerFocus {
  if (opts?.scrollTo === "evidence") return "evidence";
  if (opts?.scrollTo === "history") {
    return {
      section: "history",
      messageSeq: opts.messageSeq,
      roundJobId: opts.roundJobId,
    };
  }
  return null;
}

/** The active session's drawer: its worklog or one worker, beside whichever column is on screen. */
export function createShellSessionDrawer({ appStore, recents, activeChat,
  revealConversation, resumeSession, navigateFromSearch, revealFromSearch }: SessionDrawerDependencies) {
  const [drawerContent, setDrawerContent] = createSignal<SessionDrawerContent | null>(null);
  const workersOpen = () => drawerContent() === "worker";
  const worklogOpen = () => drawerContent() === "worklog";
  const [selectedWorkerId, setSelectedWorkerId] = createSignal<string | null>(
    null,
  );
  const [workerDrawerFocus, setWorkerDrawerFocus] =
    createSignal<WorkerDrawerFocus>(null);
  let returnFocusEl: HTMLElement | null = null;
  let returnScrollTop: number | null = null;
  let notificationVisit = 0;
  let chatVisit = 0;

  const clearReturnAnchor = () => {
    returnFocusEl = null;
    returnScrollTop = null;
  };

  const captureReturnAnchor = () => {
    if (typeof document === "undefined") return;
    const active = document.activeElement;
    const stream = document.querySelector<HTMLElement>(".den-chat-stream");
    if (drawerContent() === null || (active instanceof HTMLElement && stream?.contains(active))) {
      returnFocusEl = active instanceof HTMLElement ? active : returnFocusEl;
      returnScrollTop = stream ? stream.scrollTop : returnScrollTop;
    }
  };

  const observeActiveChat = () => createEffect(() => activeChat()?.sessionId, (sessionId, previous) => {
    if (sessionId === previous) return;
    chatVisit++;
    untrack(() => flushWorkerTranscriptCoalesce(appStore));
    clearReturnAnchor();
    setDrawerContent(null);
    setSelectedWorkerId(null);
    setWorkerDrawerFocus(null);
  });

  const openWorkers = (workerId?: string, opts?: OpenWorkerOptions) => {
    const chat = activeChat();
    if (!chat) return;
    captureReturnAnchor();
    setDrawerContent("worker");
    setWorkerDrawerFocus(drawerFocusFromOptions(opts));
    const list = sessionWorkers(appStore, chat.sessionId);
    if (workerId) {
      const resolved = findSessionWorker(list, workerJobRef(workerId), appStore.state.workers);
      setSelectedWorkerId(resolved?.id ?? workerId);
      return;
    }
    if (!selectedWorkerId()) {
      const first = list[0];
      if (first) setSelectedWorkerId(first.id);
    }
  };

  const openNotificationSession = (sessionId: string) => {
    const sid = sessionId.trim();
    if (!sid) return;
    const visit = ++notificationVisit;

    const direct = recents.state.recents.find((r) => r.sessionId === sid);
    if (direct) {
      void revealConversation();
      void resumeSession(direct);
      return;
    }

    const worker = latestWorkerForChildSession(
      appStore.state.workers,
      sid,
    );
    const parentSessionId = worker?.parent_session_id?.trim();
    if (worker && parentSessionId) {
      const projectId =
        worker.project_id?.trim() ||
        recents.state.recents.find((r) => r.sessionId === parentSessionId)
          ?.projectId;
      if (!projectId) return;

      void revealConversation();
      const parentRecent = recents.state.recents.find(
        (r) => r.projectId === projectId && r.sessionId === parentSessionId,
      );
      const row: RecentSession = parentRecent ?? {
        projectId,
        sessionId: parentSessionId,
        title: "",
      };
      const workerId = worker.id;
      const isVisitCurrent = () => {
        if (visit !== notificationVisit) return false;
        const chat = activeChat();
        return chat?.projectId === projectId && chat?.sessionId === parentSessionId;
      };
      void Promise.resolve(resumeSession(row)).then((admitted) => {
        if (admitted === false || !isVisitCurrent()) return;
        queueMicrotask(() => {
          if (!isVisitCurrent()) return;
          openWorkers(workerId);
        });
      }, () => undefined);
      return;
    }

    const client = getLycaonClient();
    if (!client) return;
    const startingChat = activeChat();
    const startingProjectId = startingChat?.projectId ?? null;
    const startingSessionId = startingChat?.sessionId ?? null;
    const startingEpoch = appStore.state.sessionViewEpoch;
    const startingChatVisit = chatVisit;
    const isLookupCurrent = () => {
      if (visit !== notificationVisit) return false;
      if (appStore.state.sessionViewEpoch !== startingEpoch) return false;
      if (chatVisit !== startingChatVisit) return false;
      const current = activeChat();
      return (
        (current?.projectId ?? null) === startingProjectId &&
        (current?.sessionId ?? null) === startingSessionId
      );
    };
    const reportMissingChat = () => {
      noticeReporterFor(APP_SCOPE).publish({
        code: API_ERROR_CODE.SESSION_NOT_FOUND,
        title: "Chat no longer exists",
        message: "The chat from this notification could not be opened because it no longer exists.",
        severity: "info",
      });
    };
    void client.getSession(sid).then((session) => {
      if (!isLookupCurrent()) return;
      const projectId = session.project_id?.trim();
      if (!projectId) {
        reportMissingChat();
        return;
      }
      const resolvedSessionId = session.id?.trim() || sid;
      const resolvedParentId = session.parent_session_id?.trim();
      if (resolvedParentId) {
        const parentRecent = recents.state.recents.find(
          (r) => r.projectId === projectId && r.sessionId === resolvedParentId,
        );
        const parentRow: RecentSession = parentRecent ?? {
          projectId,
          sessionId: resolvedParentId,
          title: "",
        };
        const isParentVisitCurrent = () => {
          if (visit !== notificationVisit) return false;
          const chat = activeChat();
          return chat?.projectId === projectId && chat?.sessionId === resolvedParentId;
        };
        void revealConversation();
        void Promise.resolve(resumeSession(parentRow)).then((admitted) => {
          if (admitted === false || !isParentVisitCurrent()) return;
          const openLoadedWorker = () => {
            if (!isParentVisitCurrent()) return;
            const loadedWorker = latestWorkerForChildSession(
              appStore.state.workers,
              resolvedSessionId,
            );
            if (loadedWorker) {
              openWorkers(loadedWorker.id);
              return;
            }
            void client.listWorkers(projectId, { sessionId: resolvedParentId }).then((workers) => {
              if (!isParentVisitCurrent()) return;
              const fetchedWorker =
                latestWorkerForChildSession(workers, resolvedSessionId) ??
                latestWorkerForChildSession(appStore.state.workers, resolvedSessionId);
              if (fetchedWorker) openWorkers(fetchedWorker.id);
            }, () => undefined);
          };
          queueMicrotask(openLoadedWorker);
        }, () => undefined);
        return;
      }
      void revealConversation();
      void resumeSession({
        projectId,
        sessionId: resolvedSessionId,
        title: session.title ?? "",
      });
    }, (err: unknown) => {
      if (!isLookupCurrent()) return;
      if (isSessionNotFoundError(err)) {
        reportMissingChat();
        return;
      }
      noticeReporterFor(APP_SCOPE).reportError(err);
    });
  };

  const openWorklog = () => {
    if (!activeChat()) return;
    captureReturnAnchor();
    setDrawerContent("worklog");
  };

  const closeDrawer = () => {
    setDrawerContent(null);
    const savedFocus = returnFocusEl;
    const savedScroll = returnScrollTop;
    clearReturnAnchor();
    queueMicrotask(() => {
      if (typeof document === "undefined") return;
      if (savedScroll !== null) {
        const stream = document.querySelector<HTMLElement>(".den-chat-stream");
        if (stream) {
          const motion = scrollportMotionContaining(stream);
          if (motion) {
            motion.cancelApplicationMotion();
            motion.commit(savedScroll, "jump");
          } else {
            stream.scrollTop = savedScroll;
          }
        }
      }
      if (savedFocus?.isConnected) {
        savedFocus.focus({ preventScroll: true });
      }
    });
  };

  const revealWorkerAnchor = (opts: {
    parentSessionId: string;
    workerId: string;
    childSessionId: string;
    anchor: TranscriptRevealAnchor;
  }): Promise<boolean> => {
    openWorkers(opts.workerId);
    return revealChicklet(
      () => document.querySelector<HTMLElement>(".den-worker-transcript-pane"),
      { sessionId: opts.childSessionId, anchor: opts.anchor },
      {
        waitForMount: true,
        isCurrent: () =>
          workersOpen() &&
          selectedWorkerId() === opts.workerId &&
          activeChat()?.sessionId === opts.parentSessionId,
      },
    ).then((result) => result === "revealed");
  };

  const revealInTranscript = (projectId: string | null, target: TranscriptRevealTarget) => {
    if (!projectId) return;
    void (async () => {
      await revealConversation();
      const admitted = await navigateFromSearch({
        projectId: projectId, sessionId: target.sessionId,
        reveal: target.workerId || target.checkpointId ? undefined : target.anchor
      });
      if (!admitted || activeChat()?.sessionId !== target.sessionId) return;
      if (target.checkpointId && pendingCheckpointsForSession(appStore, target.sessionId)
        .some(checkpoint => checkpoint.checkpointId === target.checkpointId)) {
        reviewPendingApproval({ sessionId: target.sessionId, checkpointId: target.checkpointId });
        return;
      }
      if (target.checkpointId && !target.workerId && target.anchor) revealFromSearch(target.anchor, projectId, target.sessionId);
      if (!target.workerId || activeChat()?.sessionId !== target.sessionId) return;
      const worker = findSessionWorker(
        sessionWorkers(appStore, target.sessionId),
        workerJobRef(target.workerId),
        appStore.state.workers,
      );
      if (target.anchor && worker?.child_session_id) {
        await revealWorkerAnchor({
          parentSessionId: target.sessionId,
          workerId: worker.id,
          childSessionId: worker.child_session_id,
          anchor: target.anchor,
        });
      } else {
        openWorkers(target.workerId);
      }
    })().catch((error) => {
      noticeReporterFor(sessionScope(projectId, target.sessionId)).reportError(error);
    });
  };

  return {
    drawerContent, workersOpen, worklogOpen, selectedWorkerId, workerDrawerFocus, observeActiveChat,
    openWorkers, openWorklog, closeDrawer, openNotificationSession, revealInTranscript, revealWorkerAnchor,
    acknowledgeDrawerFocus: () => setWorkerDrawerFocus(null)
  };
}
