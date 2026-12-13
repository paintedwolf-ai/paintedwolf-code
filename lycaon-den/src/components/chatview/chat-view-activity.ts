import { transcriptRowsForActiveCall } from "../../chat/session/transcript-tool-call-rows.ts";
import { createMemo, createSignal, onCleanup, snapshot } from "solid-js";
import { softPauseWorkerHint } from "../../chat/composer/composer-rules.ts";
import { subscribeBackgroundProcessStore } from "../../chat/tool/background-process-store.ts";
import { isBackendReachable } from "../../platform/connection/sidecar-status.ts";
import { isPromptStarting, isChatActivityLive, llmTurnFor, sessionActivityFor } from "../../chat/session/session-activity.ts";
import type { Message, TurnClock } from "../../api/types.ts";
import {
  findCurrentUserTurnStart,
  resolveThinkingActivityLabel,
} from "../../chat/session/thinking-activity-label.ts";
import { createThinkingLabelHold } from "../../chat/session/thinking-label-hold.ts";
import { useNow } from "../../time/now.ts";
import { hasImmediateWaitTransition } from "../../chat/session/wait-target-activity.ts";
import { sameSessionWorkers, sessionWorkers } from "../../chat/actions/chat-actions.ts";
import { transcriptMessageSnapshot } from "../../chat/transcript/projection/plain-message-rows.ts";
import { buildChatTranscriptBlocks } from "../../chat/workflow/workflow-spans.ts";
import { catalogWorkflowRun } from "../../workflow/workflow-run-stack.ts";
import { verboseModePref } from "../../settings/system/debug-prefs.ts";
import { projectIdForPath } from "../../store/app-state.ts";
import { sessionLauncherTiles, shouldShowSessionLauncher } from "../../workflow/session-launcher-model.ts";
import { contiguousWindowRows } from "../../chat/transcript/layout/transcript-window.ts";
import type { ChatViewProps } from "./chat-view-props.ts";

export function createChatViewActivity(props: ChatViewProps) {
  const [backgroundProcessRevision, setBackgroundProcessRevision] =
    createSignal(0);

  onCleanup(
    subscribeBackgroundProcessStore(() => {
      setBackgroundProcessRevision((n) => n + 1);
    }, () => ({ sessionId: props.sessionId, statusOnly: true })),
  );

  const offline = () => !isBackendReachable(props.appStore.state.sidecarStatus);

  const workers = createMemo(
    () => sessionWorkers(props.appStore, props.sessionId),
    { equals: sameSessionWorkers },
  );
  const chatLive = () => isChatActivityLive(props.appStore, props.sessionId);
  const stopping = () =>
    sessionActivityFor(props.appStore, props.sessionId).stopping === true;
  const llmTurn = () => llmTurnFor(props.appStore, props.sessionId);
  const waitCountdownNowMs = useNow(
    "second",
    () =>
      llmTurn()?.status === "active" &&
      llmTurn()?.waitPhase === "capacity_backoff" &&
      Boolean(llmTurn()?.nextRetryAt),
  );
  // During an active model wait, bind the existing turn clock to the logical
  // call's host startedAt so elapsed time excludes prior tool work and survives
  // reconnect without resetting.
  const effectiveTurnClock = createMemo<TurnClock | undefined>(() => {
    const turn = llmTurn();
    if (turn?.status === "active" && turn.waitPhase && turn.startedAt) {
      return {
        session_id: props.sessionId,
        running: true,
        active_ms: 0,
        work_ms: 0,
        running_at: turn.startedAt,
      };
    }
    return props.appStore.state.turnClock;
  });

  let prevTurnSnapshot: Message[] | undefined;
  let prevFullSnapshot: Message[] | undefined;
  const composerMessages = createMemo<readonly Message[]>(() => {
    const raw = props.appStore.state.messages;
    const len = raw.length;
    const transcript = props.appStore.state.transcript;
    const activities = Object.values(
      sessionActivityFor(props.appStore, props.sessionId).activities ?? {},
    );
    if (len === 0) {
      prevTurnSnapshot = undefined;
      if (prevFullSnapshot?.length === 0) return prevFullSnapshot;
      prevFullSnapshot = [];
      return prevFullSnapshot;
    }
    if (!transcript.hasTailGap) {
      const turnStart = findCurrentUserTurnStart(raw);
      if (turnStart >= 0) {
        const turnSlice = raw.slice(turnStart);
        const currentIDs = new Set(turnSlice.map(row => row.id));
        const older = new Map<string, Message>();
        for (const activity of activities) {
          const callId = activity.tool_call_id?.trim();
          const toolName = activity.tool_name?.trim().toLowerCase();
          if (activity.status !== "active" || !callId || !toolName) continue;
          const rows = transcriptRowsForActiveCall(props.appStore.state.transcriptToolCallRows, callId, toolName);
          if (rows.some(row => row.role === "assistant" && currentIDs.has(row.id))) continue;
          for (const row of rows) {
            if (!currentIDs.has(row.id)) older.set(row.id, row);
          }
        }
        const next = older.size ? [...older.values(), ...turnSlice] : turnSlice;
        prevFullSnapshot = undefined;
        if (
          prevTurnSnapshot &&
          prevTurnSnapshot.length === next.length &&
          prevTurnSnapshot.every((row, index) => row === next[index])
        ) {
          return prevTurnSnapshot;
        }
        prevTurnSnapshot = next;
        return next;
      }
    }
    prevTurnSnapshot = undefined;
    const fullSlice = raw.slice();
    if (
      prevFullSnapshot &&
      prevFullSnapshot.length === fullSlice.length &&
      prevFullSnapshot.every((m, idx) => m === fullSlice[idx])
    ) {
      return prevFullSnapshot;
    }
    prevFullSnapshot = fullSlice;
    return fullSlice;
  });

  const resolvedThinkingLabel = () => {
    backgroundProcessRevision();
    const sessionActivity = sessionActivityFor(props.appStore, props.sessionId);
    return resolveThinkingActivityLabel({
      sessionId: props.sessionId,
      messages: composerMessages(),
      activities: Object.values(sessionActivity.activities ?? {}),
      coordinatorLoop: props.appStore.state.coordinatorLoopProgress,
      progressSteps: props.appStore.state.progress?.steps,
      progressRunning: props.appStore.state.turnClock?.running,
      batchPhase: props.appStore.state.coordinatorRunContext?.batch_phase,
      activeWorkflowRun: props.appStore.state.activeWorkflowRun,
      workers: workers(),
      llmTurnActivity: llmTurn(),
      promptStarting: isPromptStarting(props.appStore, props.sessionId),
      providers: props.providers,
      providerKinds: props.providerKinds,
      nowMs: waitCountdownNowMs(),
    });
  };

  let prevModelWaitPhase: string | undefined;
  const thinkingLabel = createThinkingLabelHold({
    visible: chatLive,
    resolveLabel: resolvedThinkingLabel,
    immediate: () => {
      backgroundProcessRevision();
      const turn = llmTurn();
      const curPhase = turn?.status === "active" ? turn.waitPhase : undefined;
      const wasModelWait = prevModelWaitPhase !== undefined;
      const isModelWait = curPhase !== undefined;
      prevModelWaitPhase = curPhase;
      // Bypass label hold both while in a model wait (for 1s countdown ticks)
      // and on the edge leaving a model wait (e.g. final headers clearing waitPhase).
      if (isModelWait || wasModelWait) {
        return true;
      }
      const activities = Object.values(sessionActivityFor(props.appStore, props.sessionId).activities ?? {});
      return (
        activities.some((a) => a.status === "active" && a.kind === "running_tool" && a.progress !== undefined) ||
        hasImmediateWaitTransition(props.sessionId, activities)
      );
    },
  });

  const activeRun = () => props.appStore.state.activeWorkflowRun;
  const catalogRun = () =>
    catalogWorkflowRun(
      activeRun(),
      props.appStore.state.workflowRuns,
    );

  // A resident transcript can survive a background switch. Its messages,
  // derived blocks and artifact owner always move together at activation.
  type Presentation = { sessionId: string; messages: Message[]; blocks: ReturnType<typeof buildChatTranscriptBlocks> };
  const presentation = createMemo<Presentation | undefined>((previous) => {
    const sessionId = props.sessionId;
    if (props.appStore.state.currentSession?.id !== sessionId) {
      return previous?.sessionId === sessionId ? previous : undefined;
    }
    const transcript = props.appStore.state.transcript;
    void transcript.revision;
    const messages = props.appStore.state.transcriptSessionId === sessionId
      ? transcript.hasTailGap
        ? contiguousWindowRows(snapshot(transcript))
        : transcriptMessageSnapshot(props.appStore)
      : [];
    const blocks = buildChatTranscriptBlocks(messages, props.appStore.state.workflowRuns, activeRun(), {
      sessionId,
      verboseMode: verboseModePref(),
      workers: workers(),
      pendingCheckpoints: props.appStore.state.pendingCheckpoints,
      turnLoads: props.appStore.state.turnLoads,
    });
    return { sessionId, messages, blocks };
  });
  const spanBlocks = () => presentation()?.blocks ?? [];
  const pauseHint = () => {
    const sessionId = props.sessionId;
    if (!sessionId) return null;
    return softPauseWorkerHint(catalogRun(), workers());
  };

  const currentProject = () => {
    const list = props.projects.state.projects;
    const id =
      props.projectId ||
      projectIdForPath(list, props.projectDir) ||
      props.appStore.state.currentSession?.project_id ||
      "";
    return props.projects.byId(id);
  };
  const launcherTiles = () =>
    sessionLauncherTiles(props.appStore.state.workflowCatalog, {
      hasRepo: (currentProject()?.roots.length ?? 0) > 0,
    });
  // Seeded system messages do not hide the launcher.
  const hasStartedChat = () =>
    props.appStore.state.messages.some((m) => m.role !== "system");
  const showSessionLauncher = () =>
    shouldShowSessionLauncher({
      hasInitialPrompt: props.hasInitialPrompt,
      hasMessages: hasStartedChat(),
      hasCatalogRun: catalogRun() != null,
      streaming: isChatActivityLive(props.appStore, props.sessionId),
      tileCount: launcherTiles().length,
    });

  const sessionHoldsExternalContent = createMemo(
    () =>
      props.appStore.state.currentSession?.id === props.sessionId &&
      props.appStore.state.currentSession?.untrusted_content === true,
  );

  return { offline, workers, chatLive, stopping, thinkingLabel, effectiveTurnClock, activeRun, catalogRun, presentation, spanBlocks, pauseHint, currentProject, launcherTiles, showSessionLauncher, sessionHoldsExternalContent };
}
