import { Show } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { resyncProjectBackground, projectBackgroundFor } from "../../project/project-background-store.ts";
import { refreshProjectWatches, projectWatchesFor } from "../../watches/watches-store.ts";
import { DenButton } from "../primitives/DenButton.tsx";

type Feed = { hydrated: boolean; loading: boolean; error: string | null };
export const settled = (feed: Feed) => feed.hydrated && !feed.loading && !feed.error;

export function ActivityFeedStatus(props: {
  projectId: string;
  client: LycaonClient | null;
  hasRows: boolean;
  pending: boolean;
  lookupFailed: boolean;
  retryLookup: () => void;
}) {
  const background = () => projectBackgroundFor(props.projectId);
  const watches = () => projectWatchesFor(props.projectId);
  const loading = () => [
    !settled(background()) && !background().error && "commands",
    !settled(watches()) && !watches().error && "watches",
  ].filter(Boolean).join(" and ");

  return (
    <Show when={props.client} fallback={
      <p class="den-stage-activity-hint" role="status"
        data-testid={props.hasRows ? "project-running-reconnecting" : "project-running-unhydrated"}>
        Reconnecting to backend…
      </p>
    }>
      <Show when={loading()}>
        <p class="den-stage-activity-hint" role="status" data-testid="project-running-unhydrated">
          Loading {loading()}…
        </p>
      </Show>
      <Show when={background().error}>
        <DenButton variant="secondary" compact onClick={() => {
          if (props.client) void resyncProjectBackground(props.client, props.projectId);
        }}>Retry commands</DenButton>
      </Show>
      <Show when={watches().error}>
        <DenButton variant="secondary" compact
          onClick={() => void refreshProjectWatches(props.client, props.projectId)}>Retry watches</DenButton>
      </Show>
      <Show when={props.pending && !watches().error}>
        <Show when={props.lookupFailed} fallback={<p class="den-stage-activity-hint" role="status">Opening activity…</p>}>
          <div role="alert">Couldn’t load this watch. <DenButton variant="secondary" compact
            onClick={props.retryLookup}>Retry lookup</DenButton></div>
        </Show>
      </Show>
    </Show>
  );
}

export function ActivityEmpty() {
  return (
    <div class="den-stage-activity-empty" data-testid="activity-empty-state">
      <svg aria-hidden="true" width="16" height="16" viewBox="0 0 24 24" fill="none"
        stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round">
        <path d="M2 12h5l3-9 4 18 3-9h5" />
      </svg>
      <h2 class="text-den-body font-medium" data-testid="project-running-empty">Nothing running or watching</h2>
      <p class="den-stage-activity-hint">Start a standing watch to run a prompt on a schedule or when files or Git refs change.</p>
    </div>
  );
}
