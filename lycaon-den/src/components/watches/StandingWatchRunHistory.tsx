import { For, Show, createEffect, createMemo, createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { StandingWatch, WatchRun } from "../../api/types.ts";
import { viewerCalendarTimeFormat } from "../../time/calendar-time.ts";
import { formatRelativeTime } from "../../time/time-copy.ts";
import { formatHostWatchError, formatWatchRunStatus } from "../../watches/watch-format.ts";
import { DenButton } from "../primitives/DenButton.tsx";

type Props = {
  projectId: string;
  watch: StandingWatch;
  client: () => LycaonClient | null;
  onOpenSession: (sessionId: string) => void;
};

function formatTime(iso: string | null | undefined): string {
  if (!iso) return "—";
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? iso : formatRelativeTime(ms);
}

/** Newest-first run history list inside a selected standing watch's detail pane. */
export function StandingWatchRunHistory(props: Props) {
  const [extraRuns, setExtraRuns] = createSignal<readonly WatchRun[]>([]);
  const [nextCursor, setNextCursor] = createSignal<string | null>(null);
  const [loadingMore, setLoadingMore] = createSignal(false);

  const request = createMemo(() => {
    const watchId = props.watch.watch_id;
    const projectId = props.projectId;
    const client = props.client();
    return client && projectId && watchId ? { client, projectId, watchId } : undefined;
  }, { equals: (a, b) => a?.client === b?.client && a?.projectId === b?.projectId && a?.watchId === b?.watchId });
  type Request = NonNullable<ReturnType<typeof request>>;
  let active: Request | undefined;
  let loading: Request | undefined;
  const [error, setError] = createSignal<string>();
  const load = async (target: Request, cursor?: string) => {
    if (loading === target || active !== target) return;
    loading = target;
    setError(undefined);
    setLoadingMore(true);
    try {
      const result = await target.client.listWatchRuns(target.projectId, target.watchId,
        cursor ? { cursor, limit: 20 } : { limit: 20 });
      if (active !== target) return;
      setExtraRuns(previous => cursor ? [...previous, ...result.runs] : result.runs);
      setNextCursor(result.next_cursor ?? null);
    } catch (cause) {
      if (active === target) setError(formatHostWatchError(cause));
    } finally {
      if (active === target) {
        loading = undefined;
        setLoadingMore(false);
      }
    }
  };
  const more = () => {
    if (active) void load(active, nextCursor() ?? undefined);
  };
  createEffect(request, target => {
    active = target;
    loading = undefined;
    setExtraRuns([]);
    setNextCursor(null);
    setError(undefined);
    setLoadingMore(false);
    if (target) void load(target);
    return () => { active = undefined; };
  });

  const mergedRuns = createMemo(() => {
    const byId = new Map<string, WatchRun>();
    for (const run of [props.watch.active_run, ...(props.watch.recent_runs ?? []), ...extraRuns()]) {
      if (!run || run.watch_id !== props.watch.watch_id || run.project_id !== props.projectId) continue;
      const prev = byId.get(run.run_id);
      if (!prev || run.sequence > prev.sequence) byId.set(run.run_id, run);
    }
    return [...byId.values()].sort((a, b) =>
      Date.parse(b.created_at) - Date.parse(a.created_at) ||
      b.created_at.replace(/Z$/, "").localeCompare(a.created_at.replace(/Z$/, "")) ||
      b.run_id.localeCompare(a.run_id),
    );
  });

  return (
    <section
      class="flex flex-col gap-den-2 border-t border-den-line pt-den-3"
      aria-label="Run history"
      data-testid="standing-watch-history"
    >
      <h4 class="text-den-body font-medium text-den-text-primary">
        Run history
      </h4>
      <Show
        when={mergedRuns().length > 0}
        fallback={
          <Show when={!error() && !loadingMore() && request()}>
          <p
            class="text-den-caption text-den-text-muted"
            data-testid="standing-watch-history-empty"
          >
            No runs recorded yet.
          </p>
          </Show>
        }
      >
        <ul class="flex flex-col gap-den-1-5" data-testid="standing-watch-history-list">
          <For each={mergedRuns()} keyed={item => item.run_id}>
            {(run) => {
              const stamp = () => run().ended_at ?? run().started_at ?? run().scheduled_at;
              const stampMs = () => Date.parse(stamp());
              return (
                <li
                  class="den-stage-activity-row den-stage-activity-row-main justify-between text-den-caption"
                  data-testid={`standing-watch-history-row-${run().run_id}`}
                >
                  <div class="flex flex-wrap items-center gap-den-2">
                    <span
                      class="font-medium text-den-text-primary"
                      data-testid={`standing-watch-history-status-${run().run_id}`}
                    >
                      {formatWatchRunStatus(run().status, run().reserved_at)}
                    </span>
                    <span
                      class="text-den-text-muted"
                      data-tip={
                        Number.isNaN(stampMs())
                          ? undefined
                          : viewerCalendarTimeFormat().fullDateTime(stampMs())
                      }
                    >
                      {formatTime(stamp())}
                    </span>
                    <Show when={run().missed_count > 0}>
                      <span
                        class="text-den-text-muted"
                        data-testid={`standing-watch-history-missed-${run().run_id}`}
                      >
                        Missed {run().missed_count}
                      </span>
                    </Show>
                  </div>
                  <Show when={run().session_id} keyed>
                    {(sid) => (
                      <DenButton
                        variant="ghost"
                        compact
                        data-testid={`standing-watch-history-chat-${run().run_id}`}
                        onClick={() => props.onOpenSession(sid)}
                      >
                        Open chat
                      </DenButton>
                    )}
                  </Show>
                </li>
              );
            }}
          </For>
        </ul>
      </Show>
      <Show when={loadingMore() && !nextCursor()}><p role="status">Loading runs…</p></Show>
      <Show when={error()}>{message => (
        <div>
          <p role="alert" class="text-den-caption text-den-err">{message()}</p>
          <DenButton variant="ghost" compact onClick={more}>Retry</DenButton>
        </div>
      )}</Show>
      <Show when={nextCursor() && !error()}>
        <div>
          <DenButton
            variant="ghost"
            compact
            disabled={loadingMore()}
            data-testid="standing-watch-history-more"
            onClick={more}
          >
            {loadingMore() ? "Loading…" : "Load older runs"}
          </DenButton>
        </div>
      </Show>
    </section>
  );
}
