import { createEffect, createMemo, onCleanup, untrack } from "solid-js";
import { sessionWorkers } from "../../chat/actions/chat-actions.ts";
import { refreshSessionWorkers } from "../../chat/actions/board-actions.ts";
import { isBackendReachable } from "../../platform/connection/sidecar-status.ts";
import { flushWorkerTranscriptCoalesce } from "../../chat/worker/worker-transcript-coalesce.ts";
import {
  hydrateWorkerTranscripts,
  workersColdCacheRevision,
  workersNeedingTranscriptHydrate,
} from "../../chat/worker/worker-transcript.ts";
import {
  findSessionWorker,
  type WorkerDrawerFocus,
} from "../../chat/worker/workers-model.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { createCoalescedAsyncScheduler } from "../../store/coalesced-async.ts";
import type { Project } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { WorkersDrawer } from "./WorkersDrawer.tsx";

// Debounce background hydration across status updates.
const CLOSED_HYDRATE_COALESCE_MS = 200;

// Retry selected runs whose transcript is not durable yet.
const EMPTY_HYDRATE_RETRY_MS = [300, 1000, 2500] as const;

type Props = {
  appStore: AppStore;
  projects: readonly Project[];
  projectDir: string;
  sessionId: string;
  open: boolean;
  selectedId: string | null;
  scrollToFocus?: WorkerDrawerFocus;
  onScrollToFocusHandled?: () => void;
  /** Enables background transcript hydration. */
  backgroundHydrate?: boolean;
  onClose: () => void;
};

/** Conversation-scoped worker panel. */
export function SessionWorkersDrawer(props: Props) {
  // Read open state through a Solid owner before asynchronous hydration.
  const open = createMemo(() => props.open);
  let disposed = false;
  const offline = () => !isBackendReachable(props.appStore.state.sidecarStatus);

  const workers = createMemo(() => sessionWorkers(props.appStore, props.sessionId));

  const coldHydrateRevision = createMemo(() =>
    workersColdCacheRevision(
      props.appStore.state.messages,
      workers(),
      props.appStore.state.workerTranscripts,
      open() ? props.selectedId : null,
    ),
  );

  let hydrateGate: Promise<void> = Promise.resolve();
  let emptyRetryAttempt = 0;
  let emptyRetryTimer: ReturnType<typeof setTimeout> | undefined;

  const clearEmptyRetry = () => {
    if (emptyRetryTimer !== undefined) clearTimeout(emptyRetryTimer);
    emptyRetryTimer = undefined;
  };

  const resetEmptyRetry = () => {
    clearEmptyRetry();
    emptyRetryAttempt = 0;
  };

  const selectedWorkerStillCold = (): boolean => {
    const id = props.selectedId?.trim();
    if (!id || !open()) return false;
    const list = workers();
    const resolvedId =
      findSessionWorker(list, id, props.appStore.state.workers)?.id ?? id;
    return workersNeedingTranscriptHydrate(
      props.appStore.state.messages,
      list,
      props.appStore.state.workerTranscripts,
      { selectedWorkerId: resolvedId },
    ).some((row) => row.id === resolvedId);
  };

  const scheduleEmptyRetryIfNeeded = () => {
    clearEmptyRetry();
    if (!selectedWorkerStillCold()) {
      emptyRetryAttempt = 0;
      return;
    }
    if (emptyRetryAttempt >= EMPTY_HYDRATE_RETRY_MS.length) return;
    const delay = EMPTY_HYDRATE_RETRY_MS[emptyRetryAttempt];
    emptyRetryAttempt += 1;
    emptyRetryTimer = setTimeout(() => {
      emptyRetryTimer = undefined;
      void runTranscriptHydrate();
    }, delay);
  };

  const runTranscriptHydrate = () => {
    hydrateGate = hydrateGate
      .then(async () => {
        const client = getLycaonClient();
        if (disposed || !client || offline()) return;
        const list = workers();
        if (list.length === 0) return;
        await hydrateWorkerTranscripts(
          client,
          props.appStore.state.messages,
          list,
          props.appStore.state.workerTranscripts,
          (workerId, page) => {
            if (!disposed) props.appStore.actions.installWorkerTranscriptTail(workerId, page);
          },
          {
            selectedWorkerId: open() ? props.selectedId : null,
            limit: open() ? 4 : 8,
          },
        );
        if (!disposed) scheduleEmptyRetryIfNeeded();
      })
      .catch(() => undefined);
    return hydrateGate;
  };

  const debouncedClosedHydrate = createCoalescedAsyncScheduler(
    () => runTranscriptHydrate(),
    CLOSED_HYDRATE_COALESCE_MS,
  );

  onCleanup(() => {
    disposed = true;
    debouncedClosedHydrate.cancel();
    resetEmptyRetry();
  });

  createEffect(() => ({ sessionId: props.sessionId, open: open() }), (current, previous) => untrack(() => {
    if (current.open && !previous?.open) {
      debouncedClosedHydrate.cancel();
      flushWorkerTranscriptCoalesce(props.appStore);
      resetEmptyRetry();
      const client = getLycaonClient();
      if (client && !offline()) {
        void (async () => {
          // Refresh the run association before hydration.
          await refreshSessionWorkers(
            props.appStore,
            client,
            props.projectDir,
            props.projects,
            current.sessionId,
          ).catch(() => undefined);
          await runTranscriptHydrate();
        })();
      }
    } else if (!current.open && previous?.open) {
      flushWorkerTranscriptCoalesce(props.appStore);
      resetEmptyRetry();
    }
  }), { schedule: true });

  createEffect(() => ({
    sessionId: props.sessionId,
    open: open(),
    selected: props.selectedId ?? null,
    backgroundHydrate: props.backgroundHydrate,
    rev: coldHydrateRevision(),
  }), (current, previous) => untrack(() => {
    if (current.open) {
      const opened = previous != null && !previous.open;
      const selectedChanged = previous != null && previous.selected !== current.selected;
      const revChanged = previous != null && previous.rev !== current.rev;
      if (selectedChanged) resetEmptyRetry();
      // The open effect refreshes the roster first.
      if (!opened && (selectedChanged || revChanged)) {
        void runTranscriptHydrate();
      }
      return;
    }
    flushWorkerTranscriptCoalesce(props.appStore);
    if (current.backgroundHydrate === true) {
      debouncedClosedHydrate.schedule();
    } else {
      debouncedClosedHydrate.cancel();
    }
  }), { schedule: true });

  const rootRefs = createMemo(() => {
    const project = props.projects.find((p) =>
      p.roots?.some((r) => r.path === props.projectDir) || p.primary_root?.path === props.projectDir,
    );
    return (project?.roots ?? []).map((r) => ({
      id: r.id,
      path: r.path,
      label: r.label,
      is_primary: r.is_primary,
    }));
  });

  return (
    <WorkersDrawer
      open={open()}
      appStore={props.appStore}
      projectDir={props.projectDir}
      rootRefs={rootRefs()}
      workers={workers()}
      selectedId={props.selectedId}
      scrollToFocus={props.scrollToFocus}
      onScrollToFocusHandled={props.onScrollToFocusHandled}
      onClose={() => props.onClose()}
    />
  );
}
