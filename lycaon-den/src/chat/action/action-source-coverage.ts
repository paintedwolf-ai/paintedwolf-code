import { createEffect, createMemo, createSignal, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { isApiErrorCodeSourceObservationMissing } from "../../api/vocab-groups.generated.ts";
import type { ActionFact, CommandObservationStatus } from "../../api/types.ts";
import { subscribeSourceHistoryInvalidation } from "../../files/source/source-invalidation.ts";
import { BOUNDARY_REASONS, GAP_REASONS } from "../../files/source/source-command-window.ts";
import { combineUnkeptContent, withSourceObservation, type CardAction } from "./action-merge.ts";
import {
  ACTION_FACT_KIND,
  SOURCE_WINDOW_COVERAGE,
  SOURCE_WINDOW_GAP_REASON,
} from "../../api/vocab.generated.ts";

type FolderCoverage = NonNullable<ActionFact["source_coverage"]>[number];
type UnkeptContent = ActionFact["earlier_content_not_kept"];

// A lookup belongs to the chat and connection, across every mounted card.
type Observation = CommandObservationStatus | null;
const observations = new WeakMap<LycaonClient, Map<string, Promise<Observation>>>();

function readObservation(client: LycaonClient, project: string, chat: string, window: string): Promise<Observation> {
  const cache = observations.get(client) ?? new Map<string, Promise<Observation>>();
  observations.set(client, cache);
  const key = JSON.stringify([project, chat, window]);
  const existing = cache.get(key);
  if (existing) return existing;
  const request = client.getProjectSourceCommandObservation(project, chat, window, AbortSignal.timeout(30_000))
    .then((state) => {
      if (state.settling) cache.delete(key);
      return state;
    }, (error) => {
      if (error instanceof LycaonApiError && isApiErrorCodeSourceObservationMissing(error.code)) return null;
      cache.delete(key);
      throw error;
    });
  cache.set(key, request);
  return request;
}

export function useActionCoverage(
  action: Accessor<CardAction>,
  scope: { client?: LycaonClient | null; projectId?: string; sessionId?: string },
): Accessor<CardAction> {
  const observation = () => action().facts.find((fact) => fact.kind === ACTION_FACT_KIND.SOURCE_OBSERVATION);
  const windows = createMemo(() => observation()?.source_windows?.join(",") ?? "");
  const address = createMemo(() => {
    const { client, projectId, sessionId } = scope;
    const ids = windows();
    return client && projectId && sessionId && ids ? { client, projectId, sessionId, ids } : null;
  });
  const [loaded, setLoaded] = createSignal<{ address: ReturnType<typeof address>; coverage: FolderCoverage[]; unkept: UnkeptContent[]; unavailable: boolean }>();
  createEffect(address, (requested) => {
    if (!requested) return;
    const { client, projectId, sessionId, ids } = requested;
    let disposed = false;
    let unavailable = false;
    const pending = new Set(ids.split(","));
    const states = new Map<string, CommandObservationStatus>();
    let refreshing = false;
    let again = false;
    const refresh = async () => {
      if (refreshing) {
        again = true;
        return;
      }
      refreshing = true;
      do {
        again = false;
        await Promise.all([...pending].map(async (id) => {
          try {
            const state = await readObservation(client, projectId, sessionId, id);
            if (state) states.set(id, state);
            else unavailable = true;
            if (!state?.settling) pending.delete(id);
          } catch {
            // A later source invalidation retries transient failures.
          }
        }));
        if (disposed) return;
        const read = [...states.values()];
        setLoaded({
          address: requested, unavailable,
          coverage: read.flatMap((state) => state.coverage), unkept: read.map((state) => state.earlier_content_not_kept),
        });
      } while (again && pending.size);
      refreshing = false;
    };
    const unsubscribe = subscribeSourceHistoryInvalidation((event) => {
      if (event.projectId === projectId && pending.size) void refresh();
    });
    void refresh();
    return () => {
      disposed = true;
      unsubscribe();
    };
  });
  return createMemo(() => {
    const current = action();
    const fact = observation();
    if (!fact?.source_windows?.length) return current;
    const resolved = loaded();
    const coverage = [...(fact.source_coverage ?? []), ...(resolved && resolved.address === address() ? resolved.coverage : [])];
    const unkept = combineUnkeptContent([
      fact.earlier_content_not_kept, ...(resolved && resolved.address === address() ? resolved.unkept : []),
    ]);
    const unavailable = resolved?.address === address() && resolved?.unavailable;
    return withSourceObservation(current, coverage.length || unkept || unavailable ? {
      ...fact, source_coverage: coverage, earlier_content_not_kept: unkept,
      caption: unavailable ? "File observation unavailable for a recorded command." : undefined,
    } : undefined);
  });
}

/** The changed files of a command that cannot be put back. */
export function unkeptContentNotice(unkept: UnkeptContent): string | undefined {
  if (!unkept) return undefined;
  const files = [...unkept.paths];
  if (unkept.omitted) files.push(`${unkept.omitted.toLocaleString()} more`);
  return `Earlier content was not kept, so changes to these files can’t be undone: ${files.join(", ")}.`;
}

export function activityCoverageNotices(coverage: readonly FolderCoverage[] = []): string[] {
  const notices = new Set<string>();
  for (const entry of coverage) {
    const folder = entry.folder === "/" && entry.reason === SOURCE_WINDOW_GAP_REASON.UNCONFINED ? "Everything outside the project" : entry.folder;
    if (entry.coverage === SOURCE_WINDOW_COVERAGE.NOT_OBSERVED) {
      const reason = entry.reason ? GAP_REASONS[entry.reason] : "no reason was recorded";
      notices.add(`${folder} was not observed: ${reason}.`);
    } else if (entry.coverage === SOURCE_WINDOW_COVERAGE.PARTIAL) {
      const skipped = (entry.boundaries ?? []).map(({ path, reason }) =>
        `${path === "." ? folder : path} (${BOUNDARY_REASONS[reason]})`);
      if (entry.omitted_boundaries) skipped.push(`${entry.omitted_boundaries.toLocaleString()} more`);
      notices.add(skipped.length
        ? `Not everything in ${folder} was compared. Skipped ${skipped.join(", ")}.`
        : `Not everything in ${folder} was compared.`);
    }
  }
  return [...notices];
}
