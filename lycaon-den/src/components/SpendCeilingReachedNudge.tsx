import { Show, createMemo, createSignal, onCleanup } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type { AppNotice } from "../notices/notice-model.ts";
import type { NoticeStore } from "../notices/notice-store.ts";
import { selectSessionNotices } from "../notices/notice-select.ts";
import {
  SPEND_CEILING_NOTICE_CODE,
} from "../settings/budgets/spend-ceiling-readout.ts";
import {
  raiseEffectiveSpendCeiling,
  SpendCeilingReconcileError,
  type CommittedGlobalSpendCeiling,
  type SpendCeilingUpdate,
} from "../settings/budgets/spend-ceiling-actions.ts";
import { SystemNudge } from "./SystemNudge.tsx";

type Props = {
  client: LycaonClient;
  notices: NoticeStore;
  sessionId: string;
  projectId: string;
  /** Latest session estimate already received by the cost store. */
  spentUsd?: number;
  /** Leave unsent composer content ready for an explicit send. */
  hasUnsentContent?: boolean;
  /** Continue the stopped work after the ceiling is raised. */
  onResume: () => boolean | void | Promise<boolean | void>;
  onLimitsUpdated?: (update: SpendCeilingUpdate) => void;
  /** Navigate to Settings → Advanced → Budgets. */
  onOpenBudgets: () => void;
};

/** Returns the ceiling notice for one session. */
export function spendCeilingReachedNotice(
  notices: NoticeStore,
  sessionId: string,
): AppNotice | undefined {
  return selectSessionNotices(notices.index(), sessionId).find(
    (n) => n.code?.trim() === SPEND_CEILING_NOTICE_CODE,
  );
}

type NoticeRecoveryEntry = {
  notice: AppNotice;
  sessionId: string;
  projectId: string;
  committedGlobal?: CommittedGlobalSpendCeiling;
  raised: boolean;
};

// Recovery state follows one live NoticeStore occurrence across mount/unmount cycles.
const recoveryByStore = new WeakMap<NoticeStore, Map<string, NoticeRecoveryEntry>>();
// In-flight raise lock belongs to the project and chat so no occurrence starts a concurrent raise.
const inFlightByStore = new WeakMap<NoticeStore, Set<string>>();
const [recoveryTick, setRecoveryTick] = createSignal(0);

function inFlightKey(projectId: string, sessionId: string): string {
  return `${projectId}\0${sessionId}`;
}

function isSessionInFlight(
  notices: NoticeStore,
  projectId: string,
  sessionId: string,
): boolean {
  recoveryTick();
  return inFlightByStore.get(notices)?.has(inFlightKey(projectId, sessionId)) === true;
}

function setSessionInFlight(
  notices: NoticeStore,
  projectId: string,
  sessionId: string,
  active: boolean,
): void {
  const key = inFlightKey(projectId, sessionId);
  let set = inFlightByStore.get(notices);
  if (active) {
    if (!set) {
      set = new Set();
      inFlightByStore.set(notices, set);
    }
    if (set.has(key)) return;
    set.add(key);
    setRecoveryTick((n) => n + 1);
  } else if (set?.delete(key)) {
    setRecoveryTick((n) => n + 1);
  }
}

function noticeOccurrenceKey(row: AppNotice): string {
  return `${row.id}\0${row.createdAt}\0${row.repeats ?? 0}`;
}

function recoveryKey(projectId: string, sessionId: string, row: AppNotice): string {
  return `${projectId}\0${sessionId}\0${noticeOccurrenceKey(row)}`;
}

function storeRecoveryMap(notices: NoticeStore): Map<string, NoticeRecoveryEntry> {
  let map = recoveryByStore.get(notices);
  if (!map) {
    map = new Map();
    recoveryByStore.set(notices, map);
  }
  return map;
}

function isSameNoticeInstance(notices: NoticeStore, sessionId: string, original: AppNotice): boolean {
  const live = spendCeilingReachedNotice(notices, sessionId);
  return live === original || (
    live !== undefined &&
    live.id === original.id &&
    live.createdAt === original.createdAt &&
    (live.repeats ?? 0) === (original.repeats ?? 0)
  );
}

function pruneRetiredRecovery(notices: NoticeStore): void {
  const map = recoveryByStore.get(notices);
  if (!map || map.size === 0) return;
  for (const [key, entry] of map) {
    if (!isSameNoticeInstance(notices, entry.sessionId, entry.notice)) {
      map.delete(key);
    }
  }
}

function readRecovery(
  notices: NoticeStore,
  projectId: string,
  sessionId: string,
  row: AppNotice,
): NoticeRecoveryEntry | undefined {
  recoveryTick();
  const map = recoveryByStore.get(notices);
  const key = recoveryKey(projectId, sessionId, row);
  const entry = map?.get(key);
  if (!entry) return undefined;
  if (!isSameNoticeInstance(notices, sessionId, row)) {
    map?.delete(key);
    return undefined;
  }
  return entry;
}

function writeRecovery(
  notices: NoticeStore,
  projectId: string,
  sessionId: string,
  row: AppNotice,
  patch: Partial<Pick<NoticeRecoveryEntry, "committedGlobal" | "raised">>,
): void {
  const map = storeRecoveryMap(notices);
  const key = recoveryKey(projectId, sessionId, row);
  const prev = map.get(key) ?? {
    notice: row,
    sessionId,
    projectId,
    raised: false,
  };
  const next: NoticeRecoveryEntry = { ...prev, ...patch };
  if (!next.committedGlobal && !next.raised) {
    map.delete(key);
  } else {
    map.set(key, next);
  }
  setRecoveryTick((n) => n + 1);
}

function deleteRecovery(
  notices: NoticeStore,
  projectId: string,
  sessionId: string,
  row: AppNotice,
): void {
  const map = recoveryByStore.get(notices);
  if (map?.delete(recoveryKey(projectId, sessionId, row))) {
    setRecoveryTick((n) => n + 1);
  }
}

/** Shows actions for a parked session. */
export function SpendCeilingReachedNudge(props: Props) {
  const [failure, setFailure] = createSignal<{ occurrenceKey: string; message: string }>();
  let disposed = false;
  let activeAttempt = 0;
  onCleanup(() => {
    disposed = true;
  });

  const notice = createMemo(() => {
    pruneRetiredRecovery(props.notices);
    return spendCeilingReachedNotice(props.notices, props.sessionId);
  });

  const isBusyFor = (sessionId = props.sessionId, projectId = props.projectId) =>
    isSessionInFlight(props.notices, projectId, sessionId);

  const isRaisedFor = (row: AppNotice, sessionId = props.sessionId, projectId = props.projectId) =>
    readRecovery(props.notices, projectId, sessionId, row)?.raised === true;

  const raiseAndResume = async () => {
    const row = notice();
    if (!row) return;
    const noticeId = row.id;
    const occurrenceKey = noticeOccurrenceKey(row);
    const sessionId = props.sessionId;
    const projectId = props.projectId;
    const client = props.client;
    const notices = props.notices;
    if (isSessionInFlight(notices, projectId, sessionId)) return;
    const cachedSpent = Number.isFinite(props.spentUsd) ? props.spentUsd ?? 0 : 0;
    const onResume = props.onResume;
    const onLimitsUpdated = props.onLimitsUpdated;
    const resume = !props.hasUnsentContent;
    const attempt = ++activeAttempt;
    const isCurrentAttempt = () =>
      !disposed &&
      activeAttempt === attempt &&
      props.sessionId === sessionId &&
      props.projectId === projectId &&
      isSameNoticeInstance(notices, sessionId, row);

    setSessionInFlight(notices, projectId, sessionId, true);
    setFailure(undefined);
    try {
      if (!readRecovery(notices, projectId, sessionId, row)?.raised) {
        const summary = await client.getCostSummary(sessionId);
        if (!isCurrentAttempt()) return;
        const spent = Math.max(cachedSpent, (summary?.estimated_nano_usd ?? 0) / 1e9);
        const matchingCommitted = readRecovery(notices, projectId, sessionId, row)?.committedGlobal;
        const update = await raiseEffectiveSpendCeiling(client, projectId, spent, {
          committedGlobal: matchingCommitted,
          onGlobalAttempt: (pending) => {
            if (isSameNoticeInstance(notices, sessionId, row)) {
              writeRecovery(notices, projectId, sessionId, row, { committedGlobal: pending });
            }
          },
          onGlobalCommitted: (committed) => {
            if (isSameNoticeInstance(notices, sessionId, row)) {
              writeRecovery(notices, projectId, sessionId, row, { committedGlobal: committed });
            }
          },
          onGlobalRejected: () => {
            if (isSameNoticeInstance(notices, sessionId, row)) {
              writeRecovery(notices, projectId, sessionId, row, { committedGlobal: undefined });
            }
          },
        });
        if (isSameNoticeInstance(notices, sessionId, row)) {
          writeRecovery(notices, projectId, sessionId, row, {
            committedGlobal: undefined,
            raised: true,
          });
        }
        if (!isCurrentAttempt()) return;
        onLimitsUpdated?.(update);
      }
      if (resume && !props.hasUnsentContent) {
        const resumed = await onResume();
        if (resumed === false) throw new Error("Continuation was not submitted.");
      }
      if (isSameNoticeInstance(notices, sessionId, row)) {
        deleteRecovery(notices, projectId, sessionId, row);
        notices.dismiss(noticeId);
      }
    } catch (error) {
      if (error instanceof SpendCeilingReconcileError && isSameNoticeInstance(notices, sessionId, row)) {
        writeRecovery(notices, projectId, sessionId, row, { committedGlobal: undefined });
      }
      if (!isCurrentAttempt()) return;
      setFailure({
        occurrenceKey,
        message: isRaisedFor(row, sessionId, projectId)
          ? "The ceiling was raised, but work could not resume. Try again."
          : "Could not raise the ceiling. Try again or open budgets.",
      });
    } finally {
      setSessionInFlight(notices, projectId, sessionId, false);
      if (!isSameNoticeInstance(notices, sessionId, row)) {
        deleteRecovery(notices, projectId, sessionId, row);
      }
    }
  };

  return (
    <Show when={notice()} keyed>
      {(row) => (
        <SystemNudge
          testId="spend-ceiling-reached-nudge"
          title={row.title}
          description={<>{row.message}<Show when={failure()?.occurrenceKey === noticeOccurrenceKey(row)}><div role="alert">{failure()?.message}</div></Show></>}
          primaryAction={{
            label: props.hasUnsentContent
              ? isBusyFor() ? "Raising…" : "Raise ceiling"
              : isRaisedFor(row)
              ? isBusyFor() ? "Resuming…" : "Resume"
              : isBusyFor() ? "Raising…" : "Raise ceiling & resume",
            onClick: () => void raiseAndResume(),
            disabled: isBusyFor(),
          }}
          secondaryAction={{
            label: "Open budgets",
            onClick: () => props.onOpenBudgets(),
            disabled: isBusyFor(),
          }}
          onDismiss={() => {
            deleteRecovery(props.notices, props.projectId, props.sessionId, row);
            props.notices.dismiss(row.id);
          }}
        />
      )}
    </Show>
  );
}
