import { createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { StandingWatch } from "../../api/types.ts";
import { activityFocusRequest, clearActivityFocusRequest } from "../../platform/navigation/open-running.ts";
import { projectBackgroundFor } from "../../project/project-background-store.ts";
import { buildEditorSeedFromAgentWatch, type StandingWatchEditorSeed } from "../../watches/watch-schedule-preview.ts";
import {
  ensureSessionWatchesHydrated, projectWatchesFor, refreshSessionWatches,
  sessionWatchesFor, upsertStandingWatchInStore,
} from "../../watches/watches-store.ts";
import { seedFromExistingStandingWatch } from "../watches/StandingWatchesSection.tsx";

type Destination =
  | { kind: "create" }
  | { kind: "editor"; seed: StandingWatchEditorSeed; basis?: StandingWatch }
  | { kind: "completed"; watch: StandingWatch }
  | { kind: "session"; sessionId: string }
  | { kind: "unavailable" };

type Lookup = { serial: number; id: string; client: LycaonClient };
type Resolution = { serial: number; destination: Destination };

function standingDestination(watch?: StandingWatch): Destination {
  if (!watch) return { kind: "unavailable" };
  if (watch.state === "completed") return { kind: "completed", watch };
  if (!(watch.revision > 0)) return { kind: "unavailable" };
  return { kind: "editor", seed: seedFromExistingStandingWatch(watch), basis: watch };
}

export function createActivityDestination(
  projectId: string,
  client: () => LycaonClient | null,
  arrive: (destination: Destination) => void,
) {
  const intent = createMemo(() => {
    const request = activityFocusRequest();
    return request?.projectId === projectId ? request : undefined;
  });
  const [failed, setFailed] = createSignal<Lookup>();
  const [retry, setRetry] = createSignal(0);
  const proposal = createMemo(() => intent()?.prefillFromWatch);
  const session = () => sessionWatchesFor(proposal()?.sessionId ?? "");
  createEffect(() => ({ source: proposal(), backend: client() }), ({ source, backend }) => {
    if (source) ensureSessionWatchesHydrated(backend, source.sessionId);
  });

  let disposed = false;
  onCleanup(() => {
    disposed = true;
    const request = intent();
    if (request) clearActivityFocusRequest(request.serial);
  });
  const finish = ({ serial, destination }: Resolution) => {
    if (disposed || untrack(intent)?.serial !== serial) return;
    clearActivityFocusRequest(serial);
    arrive(destination);
  };

  const resolve = (): Resolution | Lookup | undefined => {
    const request = intent();
    const backend = client();
    if (!request || !backend) return;
    const { serial, createNew, watchId, sessionId, prefillFromWatch: source } = request;
    const project = projectWatchesFor(projectId);
    if (sessionId && !source && !watchId) {
      const bg = projectBackgroundFor(projectId);
      const present = project.activeRunBySession.has(sessionId) ||
        project.liveAgentWatches.some(w => w.session_id === sessionId) ||
        bg.runningGroups.some(group => group.sessionId === sessionId);
      if (!present && (!bg.hydrated || bg.loading || bg.error ||
        !project.hydrated || project.loading || project.error)) return;
      return { serial, destination: present ? { kind: "session", sessionId } : { kind: "unavailable" } };
    }
    if (!project.hydrated || project.loading || project.error) return;
    if (createNew) return { serial, destination: { kind: "create" } };
    const unavailable = { serial, destination: { kind: "unavailable" } } as const;
    const view = session();
    if (source && (!view.hydrated || view.loading || view.error)) return;
    const found = source && view.byHandle.get(source.handle);
    if (source && (!found || found.project_id !== projectId || found.session_id !== source.sessionId ||
      found.state !== "live" || !found.keepable || found.owner_kind !== "session")) return unavailable;
    const id = found ? found.standing_draft?.replaces : watchId;
    const basis = id ? project.standingById.get(id) : undefined;
    if (id && !basis) return { serial, id, client: backend };
    if (!found) return { serial, destination: standingDestination(basis) };
    if (basis && (basis.state === "completed" || !(basis.revision > 0))) return unavailable;
    const seed = buildEditorSeedFromAgentWatch(found, basis, Date.now());
    return { serial, destination: { kind: "editor", seed, basis } };
  };

  const resolution = createMemo(resolve);
  const lookup = createMemo(() => {
    const result = resolution();
    return result && "id" in result ? result : undefined;
  }, { equals: (a, b) => a?.serial === b?.serial && a?.client === b?.client && a?.id === b?.id });
  createEffect(resolution, result => {
    if (!result || !("destination" in result)) return;
    if (result.destination.kind === "session") arrive(result.destination);
    else finish(result);
  });
  createEffect(() => ({ request: lookup(), retry: retry() }), ({ request }) => {
    setFailed(undefined);
    if (!request) return;
    const { serial, id, client } = request;
    let current = true;
    void client.getProjectWatch(projectId, id).then(item => {
      if (!current || disposed || intent()?.serial !== serial) return;
      const watch = item.standing_watch;
      if (item.owner_kind !== "person" || item.project_id !== projectId || item.watch_id !== id ||
          !watch || watch.project_id !== projectId || watch.watch_id !== id ||
          (proposal() && watch.state === "completed")) {
        finish({ serial, destination: { kind: "unavailable" } });
      } else if (watch.state === "completed") {
        finish({ serial, destination: { kind: "completed", watch } });
      } else {
        upsertStandingWatchInStore(watch);
        if (!projectWatchesFor(projectId).standingById.has(id)) finish({ serial, destination: { kind: "unavailable" } });
      }
    }).catch(error => {
      if (!current || disposed || intent()?.serial !== serial) return;
      if (error instanceof LycaonApiError && error.status === 404) {
        finish({ serial, destination: { kind: "unavailable" } });
      } else setFailed(request);
    });
    return () => { current = false; };
  });
  return {
    pending: () => Boolean(intent()),
    sessionRequest: createMemo(() => {
      const result = resolution();
      return result && "destination" in result && result.destination.kind === "session"
        ? { serial: result.serial, sessionId: result.destination.sessionId } : undefined;
    }, { equals: (a, b) => a?.serial === b?.serial }),
    revealed: clearActivityFocusRequest,
    failed: () => Boolean(failed() || (proposal() && session().error)),
    retry() {
      if (failed()) setRetry(value => value + 1);
      else if (proposal()) void refreshSessionWatches(client(), session().sessionId);
    },
  };
}
