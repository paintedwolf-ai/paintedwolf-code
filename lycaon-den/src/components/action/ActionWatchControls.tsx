import { For, Show, createEffect, createMemo, createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { AgentWatch, AgentWatchReceipt } from "../../api/types.ts";
import { WATCH_CONDITION_KIND } from "../../api/vocab.generated.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { formatHostWatchError } from "../../watches/watch-format.ts";
import {
  cancelSessionWatchAction,
  inspectSessionWatchAction,
  setSessionWatchDeliveryAction,
} from "../../watches/watches-actions.ts";
import {
  ensureSessionWatchesHydrated,
  sessionWatchesFor,
} from "../../watches/watches-store.ts";
import { DenButton } from "../primitives/DenButton.tsx";

type Props = {
  sessionId?: string;
  processId?: string;
  client?: LycaonClient | null;
};

function canWakeWatch(watch: AgentWatch): boolean {
  if (watch.owner_kind !== "session" || watch.standing_draft != null) {
    return false;
  }
  if (
    watch.repeat &&
    watch.conditions.some((c) => c.kind === WATCH_CONDITION_KIND.TIMER)
  ) {
    return false;
  }
  return true;
}

/** Controls of the watches on a card's running process, in the expanded card. */
export function ActionWatchControls(props: Props) {
  const resolveClient = () => props.client ?? getLycaonClient();
  const [busyHandles, setBusyHandles] = createSignal<ReadonlySet<string>>(
    new Set(),
  );
  const [errorByHandle, setErrorByHandle] = createSignal<
    ReadonlyMap<string, string>
  >(new Map());

  const setBusy = (handle: string, active: boolean) => {
    setBusyHandles((prev) => {
      const next = new Set(prev);
      if (active) next.add(handle);
      else next.delete(handle);
      return next;
    });
  };

  createEffect(
    () => {
      if (!props.processId) return;
      const sid = props.sessionId?.trim();
      const client = resolveClient();
      return sid && client ? { client, sid } : undefined;
    },
    (request) => {
      if (request) untrack(() => ensureSessionWatchesHydrated(request.client, request.sid), false);
    },
  );

  const matchedWatches = createMemo((): AgentWatch[] => {
    const sid = props.sessionId?.trim();
    if (!sid || !props.processId) return [];
    return sessionWatchesFor(sid).watches.filter((watch) => watch.source_process_id === props.processId);
  });

  const receiptFor = (handle: string): AgentWatchReceipt | undefined => {
    const sid = props.sessionId?.trim();
    if (!sid) return undefined;
    const view = sessionWatchesFor(sid);
    return (
      view.receiptsByHandle.get(handle) ??
      view.byHandle.get(handle)?.final_receipt
    );
  };

  const setErr = (handle: string, msg: string | null) => {
    setErrorByHandle((prev) => {
      const next = new Map(prev);
      if (msg) next.set(handle, msg);
      else next.delete(handle);
      return next;
    });
  };

  const runAction = async (handle: string, fn: (c: LycaonClient) => Promise<unknown>) => {
    if (busyHandles().has(handle)) return;
    const client = resolveClient();
    if (!client) {
      setErr(handle, "Not connected");
      return;
    }
    setBusy(handle, true);
    setErr(handle, null);
    try {
      await fn(client);
    } catch (err) {
      setErr(handle, formatHostWatchError(err));
    } finally {
      setBusy(handle, false);
    }
  };

  return (
    <Show when={matchedWatches().length > 0}>
      <div
        class="flex flex-col gap-den-2"
        data-testid="action-watch-controls"
      >
        <For each={matchedWatches()}>
          {(watch) => {
            const sid = () => (props.sessionId ?? "").trim();
            const isBusy = () => busyHandles().has(watch.handle);
            const receipt = () => receiptFor(watch.handle);
            const errText = () => errorByHandle().get(watch.handle) ?? null;

            return (
              <div
                class="flex flex-col gap-den-1-5 rounded-den-sm border border-den-line p-den-2"
                data-testid={`action-watch-item-${watch.handle}`}
              >
                <dl class="den-action-card__facts">
                  <div data-kind="watch-handle">
                    <dt>Watch</dt>
                    <dd data-testid={`action-watch-state-${watch.handle}`}>
                      {watch.handle} ·{" "}
                      {watch.state === "live"
                        ? `Live (${watch.delivery})`
                        : `Ended (${watch.terminal_outcome ?? "terminal"})`}
                    </dd>
                  </div>
                  <div data-kind="watch-conditions">
                    <dt>Condition</dt>
                    <dd>{watch.condition_summary}</dd>
                  </div>
                  <Show when={receipt()} keyed>
                    {(rec) => (
                      <div data-kind="watch-receipt">
                        <dt>Final receipt</dt>
                        <dd data-testid={`action-watch-receipt-${watch.handle}`}>
                          {rec.terminal_outcome ?? rec.state}
                          {rec.standing_watch_id
                            ? ` · standing watch ${rec.standing_watch_id}`
                            : ""}
                        </dd>
                      </div>
                    )}
                  </Show>
                </dl>

                <div class="flex flex-wrap items-center gap-den-2">
                  <Show when={watch.state === "live" && canWakeWatch(watch)}>
                    <DenButton
                      variant="ghost"
                      compact
                      disabled={isBusy()}
                      data-testid={`action-watch-delivery-${watch.handle}`}
                      onClick={() =>
                        void runAction(watch.handle, (c) =>
                          setSessionWatchDeliveryAction(
                            c,
                            sid(),
                            watch.handle,
                            watch.delivery === "wake" ? "collect" : "wake",
                          ),
                        )
                      }
                    >
                      {watch.delivery === "wake"
                        ? "Switch to collect"
                        : "Switch to wake"}
                    </DenButton>
                  </Show>

                  <Show when={watch.state === "live"}>
                    <DenButton
                      variant="secondary"
                      compact
                      disabled={isBusy()}
                      data-testid={`action-watch-cancel-${watch.handle}`}
                      onClick={() =>
                        void runAction(watch.handle, (c) =>
                          cancelSessionWatchAction(c, sid(), watch.handle),
                        )
                      }
                    >
                      Cancel watch
                    </DenButton>
                  </Show>

                  <DenButton
                    variant="ghost"
                    compact
                    disabled={isBusy()}
                    data-testid={`action-watch-inspect-${watch.handle}`}
                    onClick={() =>
                      void runAction(watch.handle, (c) =>
                        inspectSessionWatchAction(c, sid(), watch.handle),
                      )
                    }
                  >
                    Inspect watch
                  </DenButton>
                </div>

                <Show when={errText()}>
                  {(msg) => (
                    <p
                      class="den-action-card__notice"
                      data-testid={`action-watch-error-${watch.handle}`}
                    >
                      {msg()}
                    </p>
                  )}
                </Show>
              </div>
            );
          }}
        </For>
      </div>
    </Show>
  );
}
