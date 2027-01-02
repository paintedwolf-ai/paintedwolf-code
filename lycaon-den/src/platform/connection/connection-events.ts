import { resyncSourceViews } from "../../ui/paged-view/source-view-session.ts";
import { resyncAgentPresence, retainAgentPresenceProject } from "../../files/components/agent-presence-store.ts";
import {
  applyProjectBackgroundEvent,
  applyProjectBackgroundSessionEvent,
  resyncProjectBackground,
  retainProjectBackgroundProject,
} from "../../project/project-background-store.ts";
import {
  refreshProjectWatches,
  retainProjectWatchesProject,
} from "../../watches/watches-store.ts";
import { setWalkLoadSubscription } from "../../files/walk/walk-loader.ts";
import { requestWalkRefresh } from "../../files/walk/walk-store.ts";
import { watchWindowExit } from "../windows/watch-window-exit.ts";
import { refreshWalkPreviews } from "../../files/walk/walk-preview.ts";
import { refreshSessionSnapshot } from "../../api/session-snapshot-refresh.ts";
import { reconnectDelayMs, subscribeEvents, type EventOpenReason, type EventSubscription } from "../../api/events.ts";
import { requestSourceProjectionResync } from "../../files/source/source-events.ts";
import { resyncSourceOperations } from "../../store/source-operations.ts";
import { requestFileBriefingResync } from "../../files/components/file-briefing-live.ts";
import { requestBriefingResync, setBriefingClient } from "../../briefing/briefing-live.ts";
import { requestArtifactResync } from "../../chat/visual/artifact-change-store.ts";
import type { AttentionView, CLIOpenEvent, ProjectEvent, SessionEvent } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { RecentsStore } from "../../store/recents-store.ts";
import type { ProjectsStore } from "../../store/projects-store.ts";
import type { EntityRetire } from "../../lifecycle/entity-retire.ts";
import { refreshPreflight } from "../persistence/preflight-store.ts";
import { ensureContributionFrame, invalidateContributionFrame } from "../../contributions/contribution-store.ts";
import { reconcileActiveScope } from "../../chat/session/session-reconcile.ts";
import { getBackendConnection } from "./backend.ts";
import { watchDocumentVisibilityResume } from "../visibility-resume.ts";
import { isSidecarDisconnected } from "./sidecar-status.ts";
import type { ConnectionHost } from "./connection-host.ts";
import type { ConnectionInvalidation } from "./connection-invalidation.ts";
import type { createConnectionReconcile } from "./connection-reconcile.ts";
import { connectionSourceEvents } from "./connection-source-events.ts";
import { connectionSessionEvents } from "./connection-session-events.ts";
import { PROJECT_EVENT_ACTION, SESSION_EVENT_ACTION } from "../../api/vocab.generated.ts";

type EventPorts = {
  host: Pick<ConnectionHost, "connection" | "client" | "generation" | "assertCurrent" | "getClient" | "handshake">;
  invalidation: Pick<ConnectionInvalidation, "bind" | "cancel" | "settingsEvent" | "invalidate" | "scheduleProgress">;
  reconcile: Pick<ReturnType<typeof createConnectionReconcile>, "reconcileActiveShellProject" | "handleSessionGone" | "reconnect">;
  projects(): ProjectsStore | null;
  recents(): RecentsStore | null;
  retire(): EntityRetire | null;
};
export function createConnectionEvents(ports: EventPorts) {
  setBriefingClient(() => ports.host.client);
  let eventSubscription: EventSubscription | null = null;
  let pendingEventCursor = "";
  let sseSubscribedProjectId: string | null = null;
  let stopVisibilityResume: (() => void) | undefined;
  let stopWindowExit: (() => void) | undefined;
  let reconnectRetryTimer: ReturnType<typeof setTimeout> | null = null;
  let reconnectOpenEpoch = 0;
  const clearReconnectRetry = () => {
    if (reconnectRetryTimer !== null) {
      clearTimeout(reconnectRetryTimer);
      reconnectRetryTimer = null;
    }
  };
  const projectEventListeners = new Set<(ev: ProjectEvent) => void>();
  const attentionEventListeners = new Set<(view: AttentionView) => void>();
  const attentionResyncListeners = new Set<() => void>();
  const cliOpenEventListeners = new Set<(ev: CLIOpenEvent) => void>();
  const sessionEventListeners = new Set<(ev: SessionEvent) => void>();
  /** Restart event delivery from a bootstrap boundary. */
  function resumeProjectEventsAfter(cursor: string): void {
    pendingEventCursor = cursor.trim();
    if (!pendingEventCursor || !eventSubscription) return;
    eventSubscription.resumeAfter(pendingEventCursor);
    pendingEventCursor = "";
  }

  function onProjectEvent(cb: (ev: ProjectEvent) => void): () => void {
    projectEventListeners.add(cb);
    return () => {
      projectEventListeners.delete(cb);
    };
  }

  /** Receives device-wide attention updates. */
  function onAttentionEvent(cb: (view: AttentionView) => void): () => void {
    attentionEventListeners.add(cb);
    return () => {
      attentionEventListeners.delete(cb);
    };
  }

  /** Receives device-wide CLI open events. */
  function onCLIOpenEvent(cb: (ev: CLIOpenEvent) => void): () => void {
    cliOpenEventListeners.add(cb);
    return () => {
      cliOpenEventListeners.delete(cb);
    };
  }

  /** A fresh snapshot covers events missed during disconnection. */
  function onAttentionResync(cb: () => void): () => void {
    attentionResyncListeners.add(cb);
    return () => {
      attentionResyncListeners.delete(cb);
    };
  }

  /** Receives session events for the subscribed project. */
  function onSessionEvent(cb: (ev: SessionEvent) => void): () => void {
    sessionEventListeners.add(cb);
    return () => {
      sessionEventListeners.delete(cb);
    };
  }

  function projectEventsAreSubscribed(projectId: string): boolean {
    const id = projectId.trim();
    return Boolean(id) && sseSubscribedProjectId === id && eventSubscription != null;
  }

  /** Wait for the active project's stream to connect. */
  async function waitForProjectEvents(projectId: string): Promise<boolean> {
    const id = projectId.trim();
    const subscription = eventSubscription;
    if (!id || sseSubscribedProjectId !== id || !subscription) return false;
    await subscription.ready;
    return sseSubscribedProjectId === id && eventSubscription === subscription;
  }

  function reset(): void {
    clearReconnectRetry();
    setWalkLoadSubscription(null);
    stopWindowExit?.();
    stopWindowExit = undefined;
    const previous = eventSubscription;
    eventSubscription = null;
    sseSubscribedProjectId = null;
    void previous?.close();
  }
  function dispose(): void {
    reset();
    stopVisibilityResume?.();
    stopVisibilityResume = undefined;
    ports.invalidation.cancel();
  }
  /** Subscribe to EventHub for a project UUID; replaces any prior subscription. */
  function subscribeProjectEvents(
    appStore: AppStore,
    projectId: string,
  ): void {
    const connection = getBackendConnection() ?? ports.host.connection;
    if (!connection?.apiToken) return;
    if (sseSubscribedProjectId === projectId && eventSubscription) return;
    setWalkLoadSubscription(null);

    void eventSubscription?.close();
    clearReconnectRetry();
    stopWindowExit?.();
    stopWindowExit = undefined;
    sseSubscribedProjectId = null;
    stopVisibilityResume?.();
    stopVisibilityResume = undefined;
    ports.invalidation.bind(appStore);

    retainAgentPresenceProject(projectId);
    retainProjectBackgroundProject(projectId);
    retainProjectWatchesProject(projectId);
    const resyncPresence = (reconnect = false) => {
      const client = ports.host.client;
      if (client) {
        void resyncAgentPresence(client, projectId).catch(() => undefined);
        void resyncProjectBackground(
          client,
          projectId,
          reconnect ? { reconnect: true } : undefined,
        ).catch(() => undefined);
        void refreshProjectWatches(client, projectId).catch(() => undefined);
      }
    };

    let sourceResyncedBeforeOpen = false;
    const reconcileEventState = async () => {
      sourceResyncedBeforeOpen = false;
      const client = ports.host.client;
      if (!client) return;
      const generation = ports.host.generation;
      const hostInfo = await ports.host.handshake(client, generation);
      if (!hostInfo.compatible) {
        reset();
        return;
      }
      requestSourceProjectionResync(projectId);
      resyncSourceViews(projectId);
      resyncPresence(true);
      const registry = ports.projects();
      const projects = registry
        ? await registry.refresh(client)
        : await client.listProjects();
      ports.host.assertCurrent(generation, client);
      await ports.reconcile.reconcileActiveShellProject(appStore, client);
      ports.host.assertCurrent(generation, client);
      let eventCursor: string | undefined;
      if (appStore.state.currentSession?.id) {
        eventCursor = await reconcileActiveScope(appStore, client, projects, {
          onSessionGone: ports.reconcile.handleSessionGone,
          resumeVisible: true,
          resumeEvents: false,
          shouldApply: () => generation === ports.host.generation && ports.host.client === client,
        });
      }
      ports.host.assertCurrent(generation, client);
      sourceResyncedBeforeOpen = true;
      for (const listener of attentionResyncListeners) listener();
      return eventCursor;
    };

    eventSubscription = subscribeEvents(connection, projectId, {
      project: (ev) => {
        requestWalkRefresh(ev.id);
        if (ev.action === PROJECT_EVENT_ACTION.DELETED) {
          ports.retire()?.project(ev.id);
          void ports.recents()?.removeRecentsForProject(ev.id);
        }
        for (const listener of projectEventListeners) {
          listener(ev);
        }
      },
      attention: (view) => {
        for (const listener of attentionEventListeners) {
          listener(view);
        }
      },
      cli_open: (ev) => {
        for (const listener of cliOpenEventListeners) {
          listener(ev);
        }
      },
      session: (ev) => {
        requestWalkRefresh(ev.project_id);
        refreshWalkPreviews(ev.project_id, ev.id);
        applyProjectBackgroundSessionEvent(ev, ports.host.client);
        for (const listener of sessionEventListeners) {
          listener(ev);
        }
        if (ev.action === SESSION_EVENT_ACTION.DELETED) {
          ports.reconcile.handleSessionGone(
            { projectId: ev.project_id, sessionId: ev.id },
            { confirmedDeletion: true },
          );
          return;
        }
        const title = ev.title?.trim();
        const recents = ports.recents();
        if (!title || !recents) return;
        // Session events refresh recents without changing their order.
        void recents.registerSession({
          projectId: ev.project_id,
          sessionId: ev.id,
          title,
        });
      },
      ...connectionSourceEvents,
      project_background: (ev) => {
        applyProjectBackgroundEvent(ev, ports.host.client);
      },
      ...connectionSessionEvents(
        appStore,
        ports.host.getClient,
        (sessionId) => ports.invalidation.scheduleProgress(appStore, sessionId),
      ),
    }, {
      appStore,
      storeActions: appStore.actions,
      onReconcile: reconcileEventState,
      onError: () => {
        reconnectOpenEpoch++;
        clearReconnectRetry();
        setWalkLoadSubscription(null);
      },
      onReconnectAttempt: () => {
        reconnectOpenEpoch++;
        clearReconnectRetry();
        setWalkLoadSubscription(null);
      },
      onOpen: (reason: EventOpenReason) => {
        const openEpoch = ++reconnectOpenEpoch;
        const applyOpenRefresh = (isReconnect: boolean) => {
          setWalkLoadSubscription(projectId);
          if (!sourceResyncedBeforeOpen) {
            requestSourceProjectionResync(projectId);
            resyncSourceViews(projectId);
          }
          // Transitions before this stream opened reached no handler.
          if (reason !== "resume") resyncSourceOperations();
          sourceResyncedBeforeOpen = false;
          requestWalkRefresh(projectId);
          refreshWalkPreviews(projectId);
          if (reason === "resume") return;
          requestArtifactResync(projectId);
          // Presence is held in host memory, so a fresh stream may follow a host restart.
          resyncPresence(isReconnect);
          appStore.actions.setSidecarStatus("connected");
          requestFileBriefingResync();
          requestBriefingResync();
          for (const listener of attentionResyncListeners) listener();
          void (isReconnect
            ? invalidateContributionFrame()
            : ensureContributionFrame());
          if (isReconnect) void refreshPreflight();
        };
        if (reason === "reconnect") {
          const client = ports.host.client;
          if (!client) return;
          const generation = ports.host.generation;
          const subscription = eventSubscription;
          const isOpenCurrent = () =>
            openEpoch === reconnectOpenEpoch &&
            generation === ports.host.generation &&
            ports.host.client === client &&
            eventSubscription === subscription;
          const runReconnectCheck = (attempt: number) => {
            void ports.reconcile.reconnect(appStore).then((result) => {
              if (!isOpenCurrent()) {
                return;
              }
              if (result === "compatible") {
                applyOpenRefresh(true);
                return;
              }
              if (result === "unknown") {
                clearReconnectRetry();
                reconnectRetryTimer = setTimeout(() => {
                  reconnectRetryTimer = null;
                  if (!isOpenCurrent()) {
                    return;
                  }
                  runReconnectCheck(attempt + 1);
                }, reconnectDelayMs(attempt));
              }
            });
          };
          clearReconnectRetry();
          runReconnectCheck(1);
          return;
        }
        applyOpenRefresh(false);
      },
      onSettingsEvent: event => ports.invalidation.settingsEvent(appStore, event),
      onInvalidate: (keys, scope) => ports.invalidation.invalidate(appStore, keys, scope),
    });
    if (pendingEventCursor) {
      eventSubscription.resumeAfter(pendingEventCursor);
      pendingEventCursor = "";
    }

    sseSubscribedProjectId = projectId;

    stopWindowExit = watchWindowExit(() => undefined, {
      beforeDestroy: async () => {
        setWalkLoadSubscription(null);
        const subscription = eventSubscription;
        eventSubscription = null;
        sseSubscribedProjectId = null;
        await subscription?.close();
      },
      onKeepOpen: () => {
        if (!eventSubscription) subscribeProjectEvents(appStore, projectId);
      },
    });
    stopVisibilityResume = watchDocumentVisibilityResume({
      // Visibility retries disconnected streams immediately.
      isReconnecting: () => isSidecarDisconnected(appStore.state.sidecarStatus),
      wakeReconnect: () => eventSubscription?.wakeReconnect(),
      onVisible: () => {
        const sessionId = appStore.state.currentSession?.id;
        if (!sessionId || !ports.host.client) return;
        void refreshSessionSnapshot(appStore, ports.host.client, sessionId).catch(() => undefined);
      },
    });
  }

  return { resumeProjectEventsAfter, onProjectEvent, onAttentionEvent, onCLIOpenEvent, onAttentionResync, onSessionEvent, projectEventsAreSubscribed, waitForProjectEvents, subscribeProjectEvents, reset, dispose };
}
