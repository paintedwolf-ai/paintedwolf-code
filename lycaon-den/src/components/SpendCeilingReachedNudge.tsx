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
  noticeId: string;
  sessionId: string;
  projectId: string;
  inFlight: boolean;
  committedGlobal?: CommittedGlobalSpendCeiling;
  raised: boolean;
};

// Recovery state follows the live NoticeStore entry across mount/unmount cycles.
const recoveryByStore = new WeakMap<NoticeStore, Map<string, NoticeRecoveryEntry>>();
const [recoveryTick, setRecoveryTick] = createSignal(0);

function recoveryKey(projectId: string, sessionId: string, noticeId: string): string {
  return `${projectId}\0${sessionId}\0${noticeId}`;
}

function storeRecoveryMap(notices: NoticeStore): Map<string, NoticeRecoveryEntry> {
  let map = recoveryByStore.get(notices);
  if (!map) {
    map = new Map();
    recoveryByStore.set(notices, map);
  }
  return map;
}

function isNoticeLive(notices: NoticeStore, sessionId: string, noticeId: string): boolean {
  return spendCeilingReachedNotice(notices, sessionId)?.id === noticeId;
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
  let changed = false;
  for (const [key, entry] of map) {
    if (!entry.inFlight && !isNoticeLive(notices, entry.sessionId, entry.noticeId)) {
      map.delete(key);
      changed = true;
    }
  }
  if (changed) setRecoveryTick((n) => n + 1);
}

function readRecovery(
  notices: NoticeStore,
  projectId: string,
  sessionId: string,
  noticeId: string,
): NoticeRecoveryEntry | undefined {
  recoveryTick();
  const map = recoveryByStore.get(notices);
  const entry = map?.get(recoveryKey(projectId, sessionId, noticeId));
  if (!entry) return undefined;
  if (!entry.inFlight && !isNoticeLive(notices, sessionId, noticeId)) {
    map?.delete(recoveryKey(projectId, sessionId, noticeId));
    return undefined;
  }
  return entry;
}

function writeRecovery(
  notices: NoticeStore,
  projectId: string,
  sessionId: string,
  noticeId: string,
  patch: Partial<Pick<NoticeRecoveryEntry, "inFlight" | "committedGlobal" | "raised">>,
): void {
  const map = storeRecoveryMap(notices);
  const key = recoveryKey(projectId, sessionId, noticeId);
  const prev = map.get(key) ?? {
    noticeId,
    sessionId,
    projectId,
    inFlight: false,
    raised: false,
  };
  const next: NoticeRecoveryEntry = { ...prev, ...patch };
  if (!next.inFlight && !next.committedGlobal && !next.raised) {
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
  noticeId: string,
): void {
  const map = recoveryByStore.get(notices);
  if (map?.delete(recoveryKey(projectId, sessionId, noticeId))) {
    setRecoveryTick((n) => n + 1);
  }
}

/** Shows actions for a parked session. */
export function SpendCeilingReachedNudge(props: Props) {
  const [failure, setFailure] = createSignal<{ noticeId: string; message: string }>();
  let disposed = false;
  let activeAttempt = 0;
  onCleanup(() => {
    disposed = true;
  });

  const notice = createMemo(() => {
    pruneRetiredRecovery(props.notices);
    return spendCeilingReachedNotice(props.notices, props.sessionId);
  });

  const isBusyFor = (noticeId: string, sessionId = props.sessionId, projectId = props.projectId) =>
    readRecovery(props.notices, projectId, sessionId, noticeId)?.inFlight === true;

  const isRaisedFor = (noticeId: string, sessionId = props.sessionId, projectId = props.projectId) =>
    readRecovery(props.notices, projectId, sessionId, noticeId)?.raised === true;

  const raiseAndResume = async () => {
    const row = notice();
    if (!row) return;
    const noticeId = row.id;
    const sessionId = props.sessionId;
    const projectId = props.projectId;
    const client = props.client;
    const notices = props.notices;
    if (readRecovery(notices, projectId, sessionId, noticeId)?.inFlight) return;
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
      notice()?.id === noticeId;

    writeRecovery(notices, projectId, sessionId, noticeId, { inFlight: true });
    setFailure(undefined);
    try {
      if (!readRecovery(notices, projectId, sessionId, noticeId)?.raised) {
        const summary = await client.getCostSummary(sessionId);
        if (!isCurrentAttempt()) return;
        const spent = Math.max(cachedSpent, (summary?.estimated_nano_usd ?? 0) / 1e9);
        const matchingCommitted = readRecovery(notices, projectId, sessionId, noticeId)?.committedGlobal;
        const update = await raiseEffectiveSpendCeiling(client, projectId, spent, {
          committedGlobal: matchingCommitted,
          onGlobalAttempt: (pending) => {
            if (isNoticeLive(notices, sessionId, noticeId)) {
              writeRecovery(notices, projectId, sessionId, noticeId, { committedGlobal: pending });
            }
          },
          onGlobalCommitted: (committed) => {
            if (isNoticeLive(notices, sessionId, noticeId)) {
              writeRecovery(notices, projectId, sessionId, noticeId, { committedGlobal: committed });
            }
          },
          onGlobalRejected: () => {
            if (isNoticeLive(notices, sessionId, noticeId)) {
              writeRecovery(notices, projectId, sessionId, noticeId, { committedGlobal: undefined });
            }
          },
        });
        if (isNoticeLive(notices, sessionId, noticeId)) {
          writeRecovery(notices, projectId, sessionId, noticeId, {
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
        deleteRecovery(notices, projectId, sessionId, noticeId);
        notices.dismiss(noticeId);
      }
    } catch (error) {
      if (error instanceof SpendCeilingReconcileError && isNoticeLive(notices, sessionId, noticeId)) {
        writeRecovery(notices, projectId, sessionId, noticeId, { committedGlobal: undefined });
      }
      if (!isCurrentAttempt()) return;
      setFailure({
        noticeId,
        message: isRaisedFor(noticeId, sessionId, projectId)
          ? "The ceiling was raised, but work could not resume. Try again."
          : "Could not raise the ceiling. Try again or open budgets.",
      });
    } finally {
      if (isNoticeLive(notices, sessionId, noticeId)) {
        writeRecovery(notices, projectId, sessionId, noticeId, { inFlight: false });
      } else {
        deleteRecovery(notices, projectId, sessionId, noticeId);
      }
    }
  };

  return (
    <Show when={notice()} keyed>
      {(row) => (
        <SystemNudge
          testId="spend-ceiling-reached-nudge"
          title={row.title}
          description={<>{row.message}<Show when={failure()?.noticeId === row.id}><div role="alert">{failure()?.message}</div></Show></>}
          primaryAction={{
            label: props.hasUnsentContent
              ? isBusyFor(row.id) ? "Raising…" : "Raise ceiling"
              : isRaisedFor(row.id)
              ? isBusyFor(row.id) ? "Resuming…" : "Resume"
              : isBusyFor(row.id) ? "Raising…" : "Raise ceiling & resume",
            onClick: () => void raiseAndResume(),
            disabled: isBusyFor(row.id),
          }}
          secondaryAction={{
            label: "Open budgets",
            onClick: () => props.onOpenBudgets(),
            disabled: isBusyFor(row.id),
          }}
          onDismiss={() => {
            deleteRecovery(props.notices, props.projectId, props.sessionId, row.id);
            props.notices.dismiss(row.id);
          }}
        />
      )}
    </Show>
  );
}
