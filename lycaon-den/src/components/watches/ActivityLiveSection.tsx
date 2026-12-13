import { For, Show, createEffect, createMemo, createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type {
  AgentWatch,
  ProjectBackgroundProcess,
  StandingWatch,
  WatchRun,
} from "../../api/types.ts";
import { sessionTitle } from "../../chat/session/session-title.ts";
import type { ProjectBackgroundChatGroup } from "../../project/project-background-store.ts";
import { viewerCalendarTimeFormat } from "../../time/calendar-time.ts";
import { formatRelativeTime } from "../../time/time-copy.ts";
import { formatHostWatchError } from "../../watches/watch-format.ts";
import {
  cancelSessionWatchAction,
} from "../../watches/watches-actions.ts";
import { createWatchProposal } from "./watch-proposal.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { ShowLatest } from "../primitives/ShowLatest.tsx";

type Props = {
  runningGroups: readonly ProjectBackgroundChatGroup[];
  liveAgentWatches: readonly AgentWatch[];
  outstandingRuns: readonly WatchRun[];
  standingById: ReadonlyMap<string, StandingWatch>;
  sessionRequest?: { serial: number; sessionId: string };
  onRevealSession?: (serial: number, group: HTMLElement) => void;
  highlightedSessionId: string | null;
  isDisconnected: boolean;
  isStopping: (processId: string) => boolean;
  stopError: (processId: string) => string | null;
  client: () => LycaonClient | null;
  onStopProcess: (proc: ProjectBackgroundProcess) => void;
  onOpenSession: (sessionId: string) => void;
  onSelectStandingWatch: (watchId: string) => void;
  onPrefillFromAgentWatch: (watch: AgentWatch) => void;
};

function formatTimeLabel(iso: string): string {
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? "—" : formatRelativeTime(ms);
}

function formatPortsLabel(ports: readonly string[]): string {
  if (ports.length === 0) return "";
  if (ports.length === 1) return `Port ${ports[0]}`;
  return `Ports ${ports.join(", ")}`;
}

/** Section 2 of Activity: live background commands, agent watches, active standing-watch runs, and queued runs. */
export function ActivityLiveSection(props: Props) {
  const [busyWatchKey, setBusyWatchKey] = createSignal<string | null>(null);
  const [watchErrors, setWatchErrors] = createSignal<ReadonlyMap<string, string>>(
    new Map(),
  );

  const setWatchErr = (key: string, msg: string | null) => {
    setWatchErrors((prev) => {
      const next = new Map(prev);
      if (msg) next.set(key, msg);
      else next.delete(key);
      return next;
    });
  };

  const runWatchAction = async (
    key: string,
    fn: (c: LycaonClient) => Promise<unknown>,
  ) => {
    const client = props.client();
    if (!client || busyWatchKey() === key) return;
    setBusyWatchKey(key);
    setWatchErr(key, null);
    try {
      await fn(client);
    } catch (err) {
      setWatchErr(key, formatHostWatchError(err));
    } finally {
      setBusyWatchKey(null);
    }
  };

  const activeRunBySession = createMemo(() => {
    const linked = new Map<string, WatchRun>();
    for (const run of props.outstandingRuns) {
      if (run.session_id && (run.status === "running" || run.status === "waiting_for_owner")) {
        linked.set(run.session_id, run);
      }
    }
    return linked;
  });
  const ungrouped = createMemo(() =>
    props.outstandingRuns.filter((run) => !run.session_id || run.status === "queued" || run.status === "pending"),
  );
  const sessionIds = createMemo(() => {
    const ordered: string[] = [];
    const seen = new Set<string>();
    const add = (sid: string) => {
      if (sid && !seen.has(sid)) {
        seen.add(sid);
        ordered.push(sid);
      }
    };
    for (const g of props.runningGroups) add(g.sessionId);
    for (const sid of activeRunBySession().keys()) add(sid);
    for (const w of props.liveAgentWatches) add(w.session_id);
    return ordered;
  });

  const groupForSession = (sessionId: string) =>
    props.runningGroups.find((g) => g.sessionId === sessionId);

  const watchesForSession = (sessionId: string) =>
    props.liveAgentWatches.filter((w) => w.session_id === sessionId);

  const hasAnyLive = () =>
    sessionIds().length > 0 || ungrouped().length > 0;

  const renderAgentWatchRow = (w: AgentWatch, nested: boolean) => {
    const key = `${w.session_id}:${w.handle}`;
    const draft = w.standing_draft;
    const proposal = draft && createWatchProposal(w, props.client, () => props.standingById);
    const busy = () => busyWatchKey() === key || props.isDisconnected || Boolean(proposal?.busy());
    const errText = () => proposal?.error() ?? watchErrors().get(key);
    return (
      <li
        class={["flex flex-col gap-den-1-5 rounded-den-sm border border-den-line p-den-2", { "ml-den-4 bg-den-bg-base": nested }]}
        data-activity-row={`agent:${key}`}
        data-testid={`activity-agent-watch-${w.handle}`}
      >
        <div class="flex flex-wrap items-start justify-between gap-den-2">
          <div class="flex flex-col gap-den-0-5">
            <span class="text-den-body font-medium text-den-text-primary">
              {draft
                ? `Proposal: ${draft.name}`
                : nested
                  ? `Derived watch · ${w.handle}`
                  : `Watch · ${w.handle}`}
            </span>
            <span class="text-den-caption text-den-text-muted">
              {proposal?.text() ?? w.condition_summary}
              <Show when={proposal?.failed()}>
                <DenButton type="button" variant="link" onClick={() => proposal?.retry()}>Retry</DenButton>
              </Show>
            </span>
          </div>

          <div class="flex flex-wrap items-center gap-den-2">
            <Show
              when={draft != null}
              fallback={
                <>
                  <Show when={w.keepable}>
                    <DenButton
                      variant="secondary"
                      compact
                      disabled={busy()}
                      data-activity-action="watch-keep"
                      data-testid={`activity-watch-keep-${w.handle}`}
                      onClick={() => props.onPrefillFromAgentWatch(w)}
                    >
                      Keep
                    </DenButton>
                  </Show>
                  <DenButton
                    variant="secondary"
                    compact
                    disabled={busy()}
                    data-testid={`activity-watch-cancel-${w.handle}`}
                    onClick={() =>
                      void runWatchAction(key, (c) =>
                        cancelSessionWatchAction(c, w.session_id, w.handle),
                      )
                    }
                  >
                    Cancel watch
                  </DenButton>
                </>
              }
            >
              <DenButton
                variant="primary"
                compact
                disabled={busy() || proposal?.disabled()}
                data-activity-action="proposal-keep"
                data-testid={`activity-proposal-keep-${w.handle}`}
                onClick={() => proposal?.review() ? props.onPrefillFromAgentWatch(w) : void proposal?.keep()}
              >
                {proposal?.review() ? "Review changes" : "Keep"}
              </DenButton>
              <DenButton
                variant="secondary"
                compact
                disabled={busy()}
                data-activity-action="proposal-edit"
                data-testid={`activity-proposal-edit-${w.handle}`}
                onClick={() => props.onPrefillFromAgentWatch(w)}
              >
                Edit and keep
              </DenButton>
              <DenButton
                variant="ghost"
                compact
                disabled={busy()}
                data-testid={`activity-proposal-dismiss-${w.handle}`}
                onClick={() =>
                  void runWatchAction(key, (c) =>
                    cancelSessionWatchAction(c, w.session_id, w.handle),
                  )
                }
              >
                Dismiss
              </DenButton>
            </Show>
          </div>
        </div>

        <Show when={errText()}>
          {(msg) => (
            <p
              role="alert"
              class="text-den-caption text-den-err"
              data-testid={`activity-watch-error-${w.handle}`}
            >
              {msg()}
            </p>
          )}
        </Show>
      </li>
    );
  };

  return (
    <Show when={hasAnyLive()}>
      <section
        class="flex flex-col gap-den-3"
        aria-label="Live"
        data-testid="activity-live-section"
      >
        <h2 class="text-den-body font-medium text-den-text-primary">Live</h2>

        <Show when={ungrouped().length > 0}>
          <ul
            class="flex flex-col gap-den-2"
            data-testid="activity-queued-runs"
          >
            <For each={ungrouped()}>
              {(run) => (
                <li
                  class="flex flex-wrap items-center justify-between gap-den-2 rounded-den-md border border-den-line bg-den-bg-surface p-den-2-5"
                  data-activity-row={`run:${run.run_id}`}
                  data-testid={`activity-queued-run-${run.run_id}`}
                >
                  <button
                    type="button"
                    class="den-chat-content-link text-den-body font-medium"
                    data-activity-action="queued"
                    onClick={() => props.onSelectStandingWatch(run.watch_id)}
                  >
                    {run.status === "pending" ? "Waiting to start" : run.status === "queued" && !run.reserved_at ? "Queued" : run.status === "waiting_for_owner" ? "Waiting for owner" : run.status === "running" ? "Running" : "Starting"} · {run.watch_name}
                  </button>
                  <span class="text-den-caption text-den-text-muted">
                    Scheduled {formatTimeLabel(run.scheduled_at)}
                  </span>
                </li>
              )}
            </For>
          </ul>
        </Show>

        <Show when={sessionIds().length > 0}>
          <div
            class="project-running-groups flex flex-col gap-den-4"
            data-testid="project-running-groups"
          >
            <For each={sessionIds()}>
              {(sessionId) => {
                let section!: HTMLElement;
                createEffect(() => props.sessionRequest, request => {
                  if (request?.sessionId === sessionId) props.onRevealSession?.(request.serial, section);
                });
                const group = () => groupForSession(sessionId);
                const activeRun = () => activeRunBySession().get(sessionId);
                const processIds = createMemo(
                  () => group()?.processes.map((p) => p.process_id) ?? [],
                );
                const processById = (processId: string) =>
                  group()?.processes.find((p) => p.process_id === processId);
                const sessionWatches = createMemo(() =>
                  watchesForSession(sessionId),
                );
                const standaloneWatches = createMemo(() => {
                  const procSet = new Set(processIds());
                  return sessionWatches().filter(
                    (w) => !w.source_process_id || !procSet.has(w.source_process_id),
                  );
                });
                const titleText = () =>
                  sessionTitle(
                    group()?.sessionTitle ?? activeRun()?.watch_name,
                  );

                return (
                  <section
                    class={["project-running-group flex flex-col gap-den-2 rounded-den-md border bg-den-bg-surface p-den-3", {
                      "border-den-accent":
                        props.highlightedSessionId === sessionId,
                      "border-den-line":
                        props.highlightedSessionId !== sessionId,
                    }]}
                    ref={section} tabIndex={-1}
                    data-activity-row={`session:${sessionId}`}
                    data-testid={`project-running-group-${sessionId}`}
                    aria-label={titleText()}
                  >
                    <header class="project-running-group__header flex flex-wrap items-center justify-between gap-den-2">
                      <div class="flex flex-wrap items-center gap-den-2">
                        <h3
                          class="text-den-body font-medium text-den-text-primary"
                          data-testid={`project-running-group-title-${sessionId}`}
                        >
                          {titleText()}
                        </h3>
                        <Show when={activeRun()} keyed>
                          {(entry) => (
                            <button
                              type="button"
                              class="den-chat-content-link text-den-caption"
                              data-activity-action="live-run-watch"
                              data-testid={`activity-live-run-watch-${sessionId}`}
                              onClick={() =>
                                props.onSelectStandingWatch(
                                  entry.watch_id,
                                )
                              }
                            >
                              Standing watch · {entry.watch_name}
                            </button>
                          )}
                        </Show>
                        <Show when={group()?.sessionArchived}>
                          <span
                            class="rounded-den-sm border border-den-line px-den-1-5 py-den-0-5 text-den-caption text-den-text-muted"
                            data-testid={`project-running-group-archived-${sessionId}`}
                          >
                            Archived
                          </span>
                        </Show>
                      </div>
                      <Show when={processIds().length === 0}>
                        <DenButton
                          variant="ghost"
                          compact
                          onClick={() => props.onOpenSession(sessionId)}
                        >
                          Open chat
                        </DenButton>
                      </Show>
                    </header>

                    <ul class="project-running-group__list flex flex-col gap-den-2">
                      <For each={processIds()}>
                        {(processId) => {
                          const proc = () => processById(processId);
                          const derived = () =>
                            sessionWatches().filter(
                              (w) => w.source_process_id === processId,
                            );
                          return (
                            <>
                              <ShowLatest when={proc()}>
                                {(item) => (
                                  <li
                                    class="project-running-row flex flex-col gap-den-1-5 rounded-den-sm border border-den-line p-den-2-5"
                                    data-testid={`project-running-row-${processId}`}
                                  >
                                    <div class="flex items-start justify-between gap-den-3">
                                      <code
                                        class="project-running-row__command font-mono text-den-body text-den-text-primary break-all"
                                        data-testid={`project-running-command-${processId}`}
                                      >
                                        {item().command}
                                      </code>
                                      <div class="project-running-row__actions flex shrink-0 items-center gap-den-2">
                                        <DenButton
                                          variant="ghost"
                                          compact
                                          data-testid={`project-running-open-chat-${processId}`}
                                          onClick={() =>
                                            props.onOpenSession(
                                              item().session_id,
                                            )
                                          }
                                        >
                                          Open chat
                                        </DenButton>
                                        <DenButton
                                          variant="secondary"
                                          compact
                                          data-testid={`project-running-stop-${processId}`}
                                          aria-label={`Stop ${item().command}`}
                                          disabled={
                                            props.isStopping(processId) ||
                                            props.isDisconnected
                                          }
                                          onClick={() =>
                                            props.onStopProcess(item())
                                          }
                                        >
                                          {props.isStopping(processId)
                                            ? "Stopping…"
                                            : "Stop"}
                                        </DenButton>
                                      </div>
                                    </div>

                                    <div class="project-running-row__meta flex flex-wrap items-center gap-den-3 text-den-caption text-den-text-muted">
                                      <Show when={item().ports.length > 0}>
                                        <span
                                          data-testid={`project-running-ports-${processId}`}
                                        >
                                          {formatPortsLabel(item().ports)}
                                        </span>
                                      </Show>
                                      <Show when={item().working_dir}>
                                        <span
                                          class="font-mono"
                                          data-testid={`project-running-workdir-${processId}`}
                                        >
                                          {item().working_dir}
                                        </span>
                                      </Show>
                                      <span
                                        data-testid={`project-running-started-${processId}`}
                                        data-tip={viewerCalendarTimeFormat().fullDateTime(
                                          Date.parse(item().started_at),
                                        )}
                                      >
                                        Started{" "}
                                        {formatTimeLabel(item().started_at)}
                                      </span>
                                    </div>

                                    <Show when={props.stopError(processId)}>
                                      {(errText) => (
                                        <p
                                          role="alert"
                                          class="text-den-caption text-den-err"
                                          data-testid={`project-running-stop-error-${processId}`}
                                        >
                                          {errText()}
                                        </p>
                                      )}
                                    </Show>
                                  </li>
                                )}
                              </ShowLatest>
                              <For each={derived()}>
                                {(dw) => renderAgentWatchRow(dw, true)}
                              </For>
                            </>
                          );
                        }}
                      </For>

                      <For each={standaloneWatches()}>
                        {(sw) => renderAgentWatchRow(sw, false)}
                      </For>
                    </ul>
                  </section>
                );
              }}
            </For>
          </div>
        </Show>
      </section>
    </Show>
  );
}
