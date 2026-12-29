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

type CommittedPhase = {
  noticeId: string;
  sessionId: string;
  projectId: string;
  committed: CommittedGlobalSpendCeiling;
};

type RaisedScope = {
  noticeId: string;
  sessionId: string;
  projectId: string;
};

/** Shows actions for a parked session. */
export function SpendCeilingReachedNudge(props: Props) {
  const [busy, setBusy] = createSignal(false);
  const [raisedScope, setRaisedScope] = createSignal<RaisedScope>();
  const [committedPhase, setCommittedPhase] = createSignal<CommittedPhase>();
  const [failure, setFailure] = createSignal<{ noticeId: string; message: string }>();
  let disposed = false;
  let activeAttempt = 0;
  onCleanup(() => {
    disposed = true;
  });

  const notice = createMemo(() =>
    spendCeilingReachedNotice(props.notices, props.sessionId),
  );

  const isRaisedFor = (noticeId: string, sessionId = props.sessionId, projectId = props.projectId) => {
    const scope = raisedScope();
    return scope?.noticeId === noticeId && scope.sessionId === sessionId && scope.projectId === projectId;
  };

  const raiseAndResume = async () => {
    const row = notice();
    if (!row || busy()) return;
    const noticeId = row.id;
    const sessionId = props.sessionId;
    const projectId = props.projectId;
    const client = props.client;
    const notices = props.notices;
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

    setBusy(true);
    setFailure(undefined);
    try {
      if (!isRaisedFor(noticeId, sessionId, projectId)) {
        const summary = await client.getCostSummary(sessionId);
        if (!isCurrentAttempt()) return;
        const spent = Math.max(cachedSpent, (summary?.estimated_nano_usd ?? 0) / 1e9);
        const pending = committedPhase();
        const matchingCommitted =
          pending &&
          pending.noticeId === noticeId &&
          pending.sessionId === sessionId &&
          pending.projectId === projectId
            ? pending.committed
            : undefined;
        const update = await raiseEffectiveSpendCeiling(client, projectId, spent, {
          committedGlobal: matchingCommitted,
          onGlobalCommitted: (committed) => {
            if (!disposed) {
              setCommittedPhase({ noticeId, sessionId, projectId, committed });
            }
          },
        });
        if (!isCurrentAttempt()) return;
        setCommittedPhase(undefined);
        onLimitsUpdated?.(update);
        setRaisedScope({ noticeId, sessionId, projectId });
      }
      if (resume && !props.hasUnsentContent) {
        const resumed = await onResume();
        if (!isCurrentAttempt()) return;
        if (resumed === false) throw new Error("Continuation was not submitted.");
      }
      if (!isCurrentAttempt()) return;
      notices.dismiss(noticeId);
    } catch (error) {
      if (error instanceof SpendCeilingReconcileError && !disposed) {
        const pending = committedPhase();
        if (pending?.noticeId === noticeId && pending.sessionId === sessionId && pending.projectId === projectId) {
          setCommittedPhase(undefined);
        }
      }
      if (!isCurrentAttempt()) return;
      setFailure({
        noticeId,
        message: isRaisedFor(noticeId, sessionId, projectId)
          ? "The ceiling was raised, but work could not resume. Try again."
          : "Could not raise the ceiling. Try again or open budgets.",
      });
    } finally {
      if (!disposed && activeAttempt === attempt) {
        setBusy(false);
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
              ? busy() ? "Raising…" : "Raise ceiling"
              : isRaisedFor(row.id)
              ? busy() ? "Resuming…" : "Resume"
              : busy() ? "Raising…" : "Raise ceiling & resume",
            onClick: () => void raiseAndResume(),
            disabled: busy(),
          }}
          secondaryAction={{
            label: "Open budgets",
            onClick: () => props.onOpenBudgets(),
            disabled: busy(),
          }}
          onDismiss={() => props.notices.dismiss(row.id)}
        />
      )}
    </Show>
  );
}
