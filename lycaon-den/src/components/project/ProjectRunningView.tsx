import { Show, createEffect, createMemo, createSignal, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { StandingWatch } from "../../api/types.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { isSidecarDisconnected } from "../../platform/connection/sidecar-status.ts";
import {
  openRunningStage, type OpenRunningRequest,
} from "../../platform/navigation/open-running.ts";
import {
  ensureProjectBackgroundHydrated,
  projectBackgroundFor,
  stopProjectBackgroundCommand,
} from "../../project/project-background-store.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { createActivityActions } from "../watches/activity-actions.ts";
import { createBlankEditorSeed, type StandingWatchEditorSeed } from "../../watches/watch-schedule-preview.ts";
import {
  ensureProjectWatchesHydrated,
  projectWatchesFor,
} from "../../watches/watches-store.ts";
import { BrowseStagePanel } from "../browse/BrowseStagePanel.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import type { StageBack } from "../shell/StageBackChip.tsx";
import { ActivityEndedSection } from "../watches/ActivityEndedSection.tsx";
import { ActivityLiveSection } from "../watches/ActivityLiveSection.tsx";
import { StandingWatchesSection } from "../watches/StandingWatchesSection.tsx";
import { StandingWatchEditor } from "../watches/StandingWatchEditor.tsx";
import { StandingWatchRunHistory } from "../watches/StandingWatchRunHistory.tsx";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { ThemeIcon } from "../primitives/ThemeIcon.tsx";
import { navigateFromActivity } from "../../platform/navigation/activity-navigation.ts";
import { createActivityDestination } from "./activity-destination.ts";
import { captureActivityPosition, revealActivityControl, revealActivityRow } from "./activity-viewport.ts";
import { ActivityEmpty, ActivityFeedStatus, settled } from "./ActivityFeedStatus.tsx";

type Props = {
  projectId: string;
  appStore: AppStore;
  client?: LycaonClient | null;
  back?: StageBack | null;
  onOpenSession: (sessionId: string) => void;
};

/** Activity's project boundary retires pending lookups and edits on a forced switch. */
export function ProjectRunningView(props: Props) {
  return (
    <Show when={props.projectId} keyed>
      {projectId => <ActivityStage {...props} projectId={projectId} />}
    </Show>
  );
}

type Editor = { seed: StandingWatchEditorSeed; basis?: StandingWatch };

function ActivityStage(props: Props) {
  const projectId = props.projectId;
  const [expanded, setExpanded] = createSignal<string | null>(null);
  const [ended, setEnded] = createSignal(false);
  const [editor, setEditor] = createSignal<Editor>();
  const [completed, setCompleted] = createSignal<StandingWatch>();
  const [highlighted, setHighlighted] = createSignal<string | null>(null);
  const [unavailable, setUnavailable] = createSignal(false);
  const client = () => props.appStore.state.sidecarStatus === "connected"
    ? props.client === undefined ? getLycaonClient() : props.client
    : null;
  const actions = createActivityActions(client);
  const [narrow, setNarrow] = createSignal(false);
  const background = () => projectBackgroundFor(projectId);
  const watches = () => projectWatchesFor(projectId);
  let viewport!: HTMLElement;
  let title!: HTMLElement;
  let restore: ReturnType<typeof captureActivityPosition> | undefined;
  let origin: HTMLElement | null = null;
  let returning: string | undefined;
  const remember = () => {
    if (viewport?.isConnected && !untrack(completed)) {
      restore = captureActivityPosition(viewport, origin);
    }
  };
  const cancel = () => {
    returning = "restore";
    setEditor(undefined);
    if (completed()) {
      returning = undefined;
      queueMicrotask(() => { if (viewport.isConnected) restore?.(viewport, title); });
    }
    setCompleted(undefined);
  };
  const edit = (seed: StandingWatchEditorSeed, basis?: StandingWatch) => {
    remember();
    setUnavailable(false);
    setCompleted(undefined);
    setEditor({ seed, basis });
  };
  const showSaved = (watch: StandingWatch) => {
    returning = "watch:" + watch.watch_id;
    setExpanded(watch.watch_id);
    setEditor(undefined);
  };
  const reveal = (key: string) => queueMicrotask(() => {
    if (viewport?.isConnected && !editor()) revealActivityRow(viewport, key);
  });

  const isDisconnected = () => isSidecarDisconnected(props.appStore.state.sidecarStatus);

  createEffect(client, backend => {
    ensureProjectBackgroundHydrated(backend, projectId);
    ensureProjectWatchesHydrated(backend, projectId);
  });
  const destination = createActivityDestination(projectId, client, result => {
    setUnavailable(result.kind === "unavailable");
    switch (result.kind) {
      case "editor": return edit(result.seed, result.basis);
      case "create": return edit(createBlankEditorSeed());
      case "completed":
        remember();
        setCompleted(result.watch);
        return;
      case "session":
        setHighlighted(result.sessionId);
        break;
    }
    setCompleted(undefined);
  });

  const route = (request: OpenRunningRequest) => {
    openRunningStage({ ...request, projectId }, "local");
  };
  const listMounted = (element: HTMLElement) => {
    viewport = element;
    const key = returning;
    returning = undefined;
    if (!key) return;
    if (key === "restore") queueMicrotask(() => {
      if (element.isConnected) restore?.(element, title);
    });
    else reveal(key);
  };
  const anyRows = () => Boolean(
    watches().standingWatches.length || background().runningGroups.length ||
    watches().liveAgentWatches.length || watches().outstandingRuns.length || background().recentlyEnded.length || watches().recentlyEndedRuns.length,
  );
  const stageError = () => {
    if (!client() || editor()) return;
    return [
      background().error && `Commands: ${background().error}`,
      watches().error && `Watches: ${watches().error}`,
    ].filter(Boolean).join(" · ") || undefined;
  };
  const titleText = () => {
    switch (editor()?.seed.mode) {
      case "keep": return "Keep as standing watch";
      case "edit": return "Edit standing watch";
      case "create": return "New standing watch";
      default: return "Activity";
    }
  };
  const canWrite = () => !!client() && settled(watches());
  const back = createMemo(() => {
    const target = props.back;
    return target && { ...target, onBack: () => void navigateFromActivity(target.onBack) };
  });
  const newWatch = () => {
    if (canWrite()) route({ createNew: true });
  };

  return (
    <BrowseStagePanel
      appStore={props.appStore}
      back={back()}
      title={<span class="den-stage-activity-title" tabindex={-1} ref={title}>{titleText()}</span>}
      primary={editor() || completed() ? undefined : (
        <div class="den-stage-activity-command">
          <DenButton variant="primary" compact class="inline-flex items-center gap-den-1" disabled={!canWrite()}
            data-activity-action="create" aria-label="New standing watch" data-tip="New standing watch"
            data-testid="activity-new-standing-watch"
            onClick={event => { origin = event.currentTarget; newWatch(); }}>
            <ThemeIcon slot="plus" size={14} />
            <span class="den-stage-activity-command__label">New standing watch</span>
          </DenButton>
        </div>
      )}
      onBandChange={tokens => setNarrow(tokens.split(" ").includes("max-560"))}
      scrollHost="content"
      requireClient={false}
      testId="project-running-view"
      error={stageError()}
      errorTestId="project-running-error"
    >
      <Show when={editor()} keyed fallback={
        <Scrollport class="den-stage-activity-scroll" contentClass="den-stage-activity-content" viewportRef={listMounted}
          viewport={{
            "data-testid": "activity-list-viewport",
            onFocusIn: event => { if (event.target instanceof HTMLElement && viewport.contains(event.target)) origin = event.target; },
            onClick: event => { if (event.target instanceof Element && viewport.contains(event.target)) origin = event.target.closest("button"); },
          }}>
          <Show when={completed()} keyed fallback={
            <>
              <ActivityFeedStatus projectId={projectId} client={client()} hasRows={anyRows()}
                pending={destination.pending()} lookupFailed={destination.failed()} retryLookup={destination.retry} />
              <Show when={unavailable()}><p role="status">This activity is unavailable.</p></Show>
              <Show when={!anyRows() && client() && settled(background()) && settled(watches()) && !destination.pending()}>
                <ActivityEmpty />
              </Show>
              <StandingWatchesSection projectId={projectId} standingWatches={watches().standingWatches}
                narrow={narrow()} actions={actions} hasUnpriced={watches().hasUnpricedStandingWatch}
                onDeleted={(id, index) => {
                  if (expanded() === id) setExpanded(null);
                  queueMicrotask(() => {
                    if (!viewport?.isConnected || editor() || completed()) return;
                    const rows = watches().standingWatches;
                    const next = rows[Math.min(index, rows.length - 1)];
                    if (next) revealActivityRow(viewport, "watch:" + next.watch_id);
                    else title.closest(".den-browse-stage")?.querySelector<HTMLElement>('[data-activity-action="create"]')?.focus();
                  });
                }}
                selectedWatchId={expanded()} client={client} isDisconnected={!client()}
                onSelectWatch={setExpanded} onEdit={(id, trigger) => { origin = trigger; route({ watchId: id }); }}
                onOpenSession={props.onOpenSession} />
              <ActivityLiveSection actions={actions}
                runningGroups={background().runningGroups}
                liveAgentWatches={watches().liveAgentWatches}
                outstandingRuns={watches().outstandingRuns}
                standingById={watches().standingById}
                highlightedSessionId={highlighted()}
                sessionRequest={destination.sessionRequest()}
                onRevealSession={(serial, group) => {
                  revealActivityControl(viewport, group);
                  destination.revealed(serial);
                }}
                isDisconnected={!client()}
                isStopping={id => background().stoppingIds.has(id)}
                stopError={id => background().stopErrors.get(id) ?? null}
                client={client}
                onStopProcess={process => {
                  const backend = client();
                  if (backend) void stopProjectBackgroundCommand(backend, projectId, process.process_id);
                }}
                onOpenSession={props.onOpenSession}
                onSelectStandingWatch={watchId => route({ watchId })}
                onPrefillFromAgentWatch={watch => route({ prefillFromWatch: {
                  sessionId: watch.session_id, handle: watch.handle,
                } })}
              />
              <ActivityEndedSection expanded={ended()} onToggle={() => setEnded(value => !value)}
                endedProcesses={background().recentlyEnded}
                endedRuns={watches().recentlyEndedRuns}
                onOpenSession={props.onOpenSession} />
            </>
          }>
            {watch => (
              <>
                <DenButton variant="secondary" compact autofocus onClick={cancel}>Return to Activity</DenButton>
                <h2>{watch.name}</h2>
                <StandingWatchRunHistory projectId={projectId} watch={watch} client={client}
                  onOpenSession={props.onOpenSession} />
              </>
            )}
          </Show>
        </Scrollport>
      }>
        {session => (
          <StandingWatchEditor projectId={projectId} seed={session.seed} existingWatch={session.basis}
            client={client} canSave={canWrite()} onSaved={showSaved} onCancel={cancel}
            onDiscard={() => setEditor(undefined)}
            onReload={() => {
              const source = session.seed.keepSource;
              if (source) route({ prefillFromWatch: source });
              else route({ watchId: session.seed.watchId });
            }} />
        )}
      </Show>
    </BrowseStagePanel>
  );
}
