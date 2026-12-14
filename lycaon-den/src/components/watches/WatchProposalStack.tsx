import { For, Show, createEffect, createMemo, createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { createWatchProposal } from "./watch-proposal.ts";
import type { AgentWatch } from "../../api/types.ts";
import { openRunningStage } from "../../platform/navigation/open-running.ts";
import { viewerCalendarTimeFormat } from "../../time/calendar-time.ts";
import { formatFirstPromptLine, formatHostWatchError } from "../../watches/watch-format.ts";
import { cancelSessionWatchAction } from "../../watches/watches-actions.ts";
import {
  ensureProjectWatchesHydrated,
  ensureSessionWatchesHydrated,
  hideProposalOverflow,
  isProposalOverflowHidden,
  projectWatchesFor,
  sessionWatchesFor,
} from "../../watches/watches-store.ts";
import type { SlotContent } from "../../ui/slot-content.ts";
import { SystemNudge } from "../SystemNudge.tsx";

type Props = {
  sessionId: string;
  projectId: string;
  client: () => LycaonClient | null;
  announceLive?: boolean;
};

function hasSessionWatchProposals(sessionId: string): boolean {
  return sessionWatchesFor(sessionId).proposals.length > 0;
}

function observeWatchProposalHydration(
  client: () => LycaonClient | null,
  sessionId: () => string,
  projectId: () => string,
) {
  createEffect(() => ({
    host: client(), sid: sessionId().trim(), pid: projectId().trim(),
  }), ({ host, sid, pid }) => untrack(() => {
    if (!host) return;
    if (sid) ensureSessionWatchesHydrated(host, sid);
    if (pid) ensureProjectWatchesHydrated(host, pid);
  }));
}

export function createWatchProposalSlot(args: {
  sessionId: () => string;
  projectId: () => string;
  client: () => LycaonClient | null;
  announceLive: () => boolean;
}): SlotContent {
  observeWatchProposalHydration(args.client, args.sessionId, args.projectId);
  return {
    present: () => hasSessionWatchProposals(args.sessionId()),
    children: () => (
      <WatchProposalStack
        sessionId={args.sessionId()}
        projectId={args.projectId()}
        client={args.client}
        announceLive={args.announceLive()}
      />
    ),
  };
}

function formatOfferExpiry(iso: string): string {
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return iso;
  return viewerCalendarTimeFormat().fullDate(ms);
}

/** Contextual proposal card stack in the chat top dock `proposal` slot. */
function WatchProposalStack(props: Props) {
  const [busyHandles, setBusyHandles] = createSignal<ReadonlySet<string>>(
    new Set(),
  );
  const [errorsByHandle, setErrorsByHandle] = createSignal<
    ReadonlyMap<string, string>
  >(new Map());
  observeWatchProposalHydration(() => props.client(), () => props.sessionId, () => props.projectId);

  const proposals = createMemo(
    () => sessionWatchesFor(props.sessionId).proposals,
  );
  const standingById = createMemo(
    () => projectWatchesFor(props.projectId).standingById,
  );

  const visibleProposals = createMemo(() => {
    const all = proposals();
    return all.length >= 4 ? all.slice(0, 2) : all;
  });

  const overflowCount = createMemo(() => {
    const all = proposals();
    if (all.length < 4) return 0;
    if (isProposalOverflowHidden(props.sessionId, all)) return 0;
    return all.length - 2;
  });

  const setBusy = (handle: string, active: boolean) => {
    setBusyHandles((prev) => {
      const next = new Set(prev);
      if (active) next.add(handle);
      else next.delete(handle);
      return next;
    });
  };

  const setCardError = (handle: string, message: string | null) => {
    setErrorsByHandle((prev) => {
      const next = new Map(prev);
      if (message) next.set(handle, message);
      else next.delete(handle);
      return next;
    });
  };

  const handleDismiss = async (watch: AgentWatch) => {
    const client = props.client();
    if (!client || busyHandles().has(watch.handle)) return;
    setBusy(watch.handle, true);
    setCardError(watch.handle, null);
    try {
      await cancelSessionWatchAction(client, props.sessionId, watch.handle);
    } catch (err) {
      setCardError(watch.handle, formatHostWatchError(err));
    } finally {
      setBusy(watch.handle, false);
    }
  };

  const ariaLive = () =>
    props.announceLive === false ? ("off" as const) : ("polite" as const);
  return (
    <div
      class="flex flex-col gap-den-2"
      data-testid="watch-proposal-stack"
    >
      <For each={visibleProposals()} keyed={item => item.watch_id}>
        {(current) => {
          const watch = untrack(current);
          const draft = watch.standing_draft;
          if (!draft) return null;
          const proposal = createWatchProposal(current, props.client, standingById);
          const changedFieldsLine = () => {
            const basis = proposal.basis();
            const seed = proposal.intent();
            if (!basis || !seed) return;
            const fields = [...seed.changedFields];
            return "Changes " + basis.name + (fields.length ? ": " + fields.join(", ") : "");
          };
          const isBusy = () => proposal.busy() || busyHandles().has(watch.handle);
          const errText = () => proposal.error() ?? errorsByHandle().get(watch.handle);
          const firstOverlap = () => current().overlapping_standing?.[0];

          return (
            <SystemNudge
              role="status"
              ariaLive={ariaLive()}
              testId={`watch-proposal-card-${watch.handle}`}
              titleTestId={`watch-proposal-title-${watch.handle}`}
              title={`Keep ${draft.name} as a standing watch?`}
              dismissLabel="Dismiss proposal"
              dismissDisabled={isBusy()}
              dismissTestId={`watch-proposal-dismiss-${watch.handle}`}
              onDismiss={() => void handleDismiss(watch)}
              primaryAction={
                proposal.review()
                  ? {
                      label: "Review changes",
                      disabled: isBusy() || proposal.disabled(),
                      testId: `watch-proposal-review-${watch.handle}`,
                      onClick: () =>
                        openRunningStage({
                          projectId: props.projectId,
                          prefillFromWatch: {
                            sessionId: props.sessionId,
                            handle: watch.handle,
                            reviewChanges: true,
                          },
                        }),
                    }
                  : {
                      label: "Keep",
                      disabled: isBusy() || proposal.disabled(),
                      testId: `watch-proposal-keep-${watch.handle}`,
                      onClick: proposal.keep,
                    }
              }
              secondaryAction={{
                label: "Edit and keep",
                disabled: isBusy(),
                testId: `watch-proposal-edit-${watch.handle}`,
                onClick: () =>
                  openRunningStage({
                    projectId: props.projectId,
                    prefillFromWatch: {
                      sessionId: props.sessionId,
                      handle: watch.handle,
                    },
                  }),
              }}
              description={
                <div class="flex flex-col gap-den-0-5">
                  <p data-testid={`watch-proposal-when-${watch.handle}`}>
                    {proposal.text()}
                    <Show when={proposal.failed()}>
                      <DenButton type="button" variant="link" onClick={proposal.retry}>Retry</DenButton>
                    </Show>
                  </p>
                  <p data-testid={`watch-proposal-prompt-${watch.handle}`}>
                    {formatFirstPromptLine(draft.prompt)}
                  </p>
                  <Show
                    when={proposal.stale()}
                    fallback={
                      <Show when={changedFieldsLine()}>
                        {(line) => (
                          <p
                            data-testid={`watch-proposal-replaces-${watch.handle}`}
                          >
                            {line()}
                          </p>
                        )}
                      </Show>
                    }
                  >
                    <p
                      class="text-den-warn"
                      data-testid={`watch-proposal-conflict-${watch.handle}`}
                    >
                      This watch changed since the proposal
                    </p>
                  </Show>
                  <Show when={firstOverlap()} keyed>
                    {(overlap) => (
                      <p data-testid={`watch-proposal-overlap-${watch.handle}`}>
                        Similar to{" "}
                        <button
                          type="button"
                          class="den-chat-content-link"
                          onClick={() =>
                            openRunningStage({
                              projectId: props.projectId,
                              watchId: overlap.watch_id,
                            })
                          }
                        >
                          {overlap.name}
                        </button>
                      </p>
                    )}
                  </Show>
                  <p data-testid={`watch-proposal-expiry-${watch.handle}`}>
                    Offer ends {formatOfferExpiry(current().expires_at)}
                  </p>
                  <Show when={errText()}>
                    {(msg) => (
                      <p
                        class="text-den-caption text-den-err"
                        data-testid={`watch-proposal-error-${watch.handle}`}
                      >
                        {msg()}
                      </p>
                    )}
                  </Show>
                </div>
              }
            />
          );
        }}
      </For>

      <Show when={overflowCount() > 0}>
        <SystemNudge
          role="status"
          ariaLive={ariaLive()}
          testId="watch-proposal-overflow-card"
          title={`${overflowCount()} more proposals`}
          primaryAction={{
            label: "Review in Activity",
            testId: "watch-proposal-overflow-review",
            onClick: () =>
              openRunningStage({
                projectId: props.projectId,
                sessionId: props.sessionId,
              }),
          }}
          dismissLabel="Hide"
          dismissTestId="watch-proposal-overflow-hide"
          onDismiss={() => hideProposalOverflow(props.sessionId, proposals())}
        />
      </Show>
    </div>
  );
}
